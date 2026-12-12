// Package ofb é o adaptador das APIs do Open Finance Brasil no perfil de segurança FAPI-BR:
// mTLS em todo o back-channel, private_key_jwt, PAR, PKCE, tokens vinculados ao certificado (RFC 8705)
// e x-fapi-interaction-id em toda chamada.
package ofb

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
	"github.com/gharachide/open-finance-investments-go/internal/observability"
	"github.com/gharachide/open-finance-investments-go/internal/pki"
	"github.com/gharachide/open-finance-investments-go/internal/security"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

const InteractionHeader = "x-fapi-interaction-id"

// TransmitterError é uma falha ao falar com uma transmissora.
type TransmitterError struct {
	Institution shared.InstitutionID
	Status      int // 0 = falha de rede/TLS
	Code        string
	Msg         string
}

func (e *TransmitterError) Error() string { return e.Msg }

// Discovery é o documento OIDC da transmissora.
type Discovery struct {
	Issuer                 string            `json:"issuer"`
	AuthorizationEndpoint  string            `json:"authorization_endpoint"`
	PAREndpoint            string            `json:"pushed_authorization_request_endpoint"`
	TokenEndpoint          string            `json:"token_endpoint"`
	JWKSURI                string            `json:"jwks_uri"`
	MTLSAliases            map[string]string `json:"mtls_endpoint_aliases"`
	CertificateBoundTokens bool              `json:"tls_client_certificate_bound_access_tokens"`
}

// RFC 8705: quando há alias mTLS, ele tem precedência para o cliente que usa certificado.
func (d Discovery) mtlsToken() string {
	return firstNonEmpty(d.MTLSAliases["token_endpoint"], d.TokenEndpoint)
}
func (d Discovery) mtlsPAR() string {
	return firstNonEmpty(d.MTLSAliases["pushed_authorization_request_endpoint"], d.PAREndpoint)
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
}

// Config do cliente.
type Config struct {
	ClientID       string
	RedirectURI    string
	Certificate    tls.Certificate // certificado de cliente (BRCAC)
	RootCAs        *x509.CertPool  // AC das transmissoras
	SigningKey     *security.SigningKey
	ConnectTimeout time.Duration
	ReadTimeout    time.Duration
	Clock          func() time.Time
	Metrics        *observability.Metrics
	Log            *slog.Logger
}

// Client fala com as transmissoras. Dois http.Client:
//   - mtls: back-channel com o certificado de cliente (PAR, token, APIs). Sem certificado, nem há handshake;
//   - public: descoberta OIDC e JWKS, que são públicos.
type Client struct {
	cfg           Config
	mtls          *http.Client
	public        *http.Client
	jwts          security.ClientJWTs
	ownThumbprint string

	mu          sync.Mutex
	discoveries map[shared.InstitutionID]Discovery
	jwks        map[shared.InstitutionID]jose.JSONWebKeySet
	appTokens   map[string]cachedToken
	appLocks    map[string]*sync.Mutex
}

type cachedToken struct {
	token     string
	expiresAt time.Time
}

func NewClient(cfg Config) (*Client, error) {
	if cfg.Certificate.Leaf == nil {
		if len(cfg.Certificate.Certificate) == 0 {
			return nil, errors.New("certificado de cliente ausente")
		}
		leaf, err := x509.ParseCertificate(cfg.Certificate.Certificate[0])
		if err != nil {
			return nil, err
		}
		cfg.Certificate.Leaf = leaf
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 2 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 5 * time.Second
	}
	transport := func(tlsCfg *tls.Config) *http.Client {
		return &http.Client{
			Timeout: cfg.ConnectTimeout + cfg.ReadTimeout,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: cfg.ConnectTimeout}).DialContext,
				TLSClientConfig:       tlsCfg,
				TLSHandshakeTimeout:   cfg.ConnectTimeout,
				ResponseHeaderTimeout: cfg.ReadTimeout,
				MaxIdleConnsPerHost:   16,
				ForceAttemptHTTP2:     true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &Client{
		cfg: cfg,
		mtls: transport(&tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cfg.Certificate}, RootCAs: cfg.RootCAs,
		}),
		public:        transport(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.RootCAs}),
		jwts:          security.ClientJWTs{Key: cfg.SigningKey, ClientID: cfg.ClientID, Now: cfg.Clock},
		ownThumbprint: pki.Thumbprint(cfg.Certificate.Leaf),
		discoveries:   map[shared.InstitutionID]Discovery{},
		jwks:          map[shared.InstitutionID]jose.JSONWebKeySet{},
		appTokens:     map[string]cachedToken{},
		appLocks:      map[string]*sync.Mutex{},
	}, nil
}

// OwnThumbprint é o x5t#S256 do nosso certificado.
func (c *Client) OwnThumbprint() string { return c.ownThumbprint }

func (c *Client) now() time.Time { return c.cfg.Clock() }

// call mede, rastreia e traduz erros de uma chamada.
func (c *Client) call(ctx context.Context, inst app.Institution, api string, fn func(ctx context.Context) error) error {
	start := time.Now()
	ctx, span := otel.Tracer("ofb").Start(ctx, "ofb "+api)
	err := fn(ctx)
	outcome := "success"
	var te *TransmitterError
	switch {
	case err == nil:
	case errors.As(err, &te) && te.Status >= 500:
		outcome = "server_error"
	case errors.As(err, &te) && te.Status > 0:
		outcome = "client_error"
	default:
		outcome = "network_error"
	}
	if err != nil {
		span.RecordError(err)
	}
	if c.cfg.Metrics != nil { // antes do End: o exemplar só é anexado a span ainda em gravação
		c.cfg.Metrics.ObserveTransmitter(ctx, string(inst.ID), api, outcome, time.Since(start))
	}
	span.End()
	return err
}

// do executa a requisição e decodifica JSON em out (se não nil). Status fora de 2xx vira TransmitterError.
func (c *Client) do(ctx context.Context, hc *http.Client, inst app.Institution, api string, req *http.Request, out any) error {
	interaction := uuid.NewString()
	req.Header.Set(InteractionHeader, interaction)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	resp, err := hc.Do(req.WithContext(ctx))
	if err != nil {
		return &TransmitterError{Institution: inst.ID, Code: "network_error", Msg: fmt.Sprintf("Falha de rede/TLS em %s: %v", api, err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if got := resp.Header.Get(InteractionHeader); got != "" && got != interaction {
		// O FAPI-BR exige que a transmissora devolva o mesmo x-fapi-interaction-id enviado.
		c.cfg.Log.WarnContext(ctx, "transmissora devolveu x-fapi-interaction-id divergente", "institution", inst.ID, "sent", interaction, "received", got)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		code, detail := errorDetail(body)
		if code == "" {
			detail = strings.TrimSpace(string(body))
			if len(detail) > 300 {
				detail = detail[:300]
			}
		} else if detail != "" {
			detail = code + " (" + detail + ")"
		} else {
			detail = code
		}
		return &TransmitterError{Institution: inst.ID, Status: resp.StatusCode, Code: code,
			Msg: fmt.Sprintf("HTTP %d em %s: %s", resp.StatusCode, api, detail)}
	}
	if out != nil && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return &TransmitterError{Institution: inst.ID, Status: resp.StatusCode, Code: "invalid_response", Msg: fmt.Sprintf("Resposta inválida em %s: %v", api, err)}
		}
	}
	return nil
}

// Discovery é cacheado por instituição.
func (c *Client) Discovery(ctx context.Context, inst app.Institution) (Discovery, error) {
	c.mu.Lock()
	d, ok := c.discoveries[inst.ID]
	c.mu.Unlock()
	if ok {
		return d, nil
	}
	err := c.call(ctx, inst, "discovery", func(ctx context.Context) error {
		req, _ := http.NewRequest(http.MethodGet, inst.Issuer+"/.well-known/openid-configuration", nil)
		return c.do(ctx, c.public, inst, "discovery", req, &d)
	})
	if err != nil {
		return d, err
	}
	c.mu.Lock()
	c.discoveries[inst.ID] = d
	c.mu.Unlock()
	return d, nil
}

// bankKey resolve o kid no JWKS do banco, recarregando uma vez se o kid for desconhecido (rotação).
func (c *Client) bankKey(ctx context.Context, inst app.Institution) security.KeyResolver {
	return func(kid string) (any, error) {
		for attempt := 0; attempt < 2; attempt++ {
			c.mu.Lock()
			set, ok := c.jwks[inst.ID]
			c.mu.Unlock()
			if ok && attempt == 0 {
				if keys := set.Key(kid); len(keys) > 0 {
					return keys[0].Key, nil
				}
			}
			d, err := c.Discovery(ctx, inst)
			if err != nil {
				return nil, err
			}
			var fresh jose.JSONWebKeySet
			if err := c.call(ctx, inst, "jwks", func(ctx context.Context) error {
				req, _ := http.NewRequest(http.MethodGet, d.JWKSURI, nil)
				return c.do(ctx, c.public, inst, "jwks", req, &fresh)
			}); err != nil {
				return nil, err
			}
			c.mu.Lock()
			c.jwks[inst.ID] = fresh
			c.mu.Unlock()
			if keys := fresh.Key(kid); len(keys) > 0 {
				return keys[0].Key, nil
			}
		}
		return nil, fmt.Errorf("kid %q desconhecido no JWKS de %s", kid, inst.ID)
	}
}

// RequestToken chama o token endpoint via mTLS com private_key_jwt.
func (c *Client) RequestToken(ctx context.Context, inst app.Institution, grant string, params url.Values) (TokenResponse, error) {
	var tr TokenResponse
	d, err := c.Discovery(ctx, inst)
	if err != nil {
		return tr, err
	}
	assertion, err := c.jwts.ClientAssertion(d.Issuer)
	if err != nil {
		return tr, err
	}
	form := url.Values{"grant_type": {grant}, "client_id": {c.cfg.ClientID},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {assertion}}
	for k, v := range params {
		form[k] = v
	}
	err = c.call(ctx, inst, "token:"+grant, func(ctx context.Context) error {
		req, _ := http.NewRequest(http.MethodPost, d.mtlsToken(), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		return c.do(ctx, c.mtls, inst, "token:"+grant, req, &tr)
	})
	return tr, err
}

// ClientCredentialsToken é reaproveitado até perto de expirar; um lock por (instituição, escopo)
// garante que só uma goroutine peça token novo.
func (c *Client) ClientCredentialsToken(ctx context.Context, inst app.Institution, scope string) (string, error) {
	key := string(inst.ID) + "|" + scope
	c.mu.Lock()
	lock, ok := c.appLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		c.appLocks[key] = lock
	}
	c.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	c.mu.Lock()
	cached, ok := c.appTokens[key]
	c.mu.Unlock()
	if ok && cached.expiresAt.After(c.now().Add(30*time.Second)) {
		return cached.token, nil
	}
	tr, err := c.RequestToken(ctx, inst, "client_credentials", url.Values{"scope": {scope}})
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.appTokens[key] = cachedToken{tr.AccessToken, c.now().Add(time.Duration(tr.ExpiresIn) * time.Second)}
	c.mu.Unlock()
	return tr.AccessToken, nil
}

// WithClientToken executa fn com o token de aplicação. Se a transmissora não reconhecer mais o token (401:
// reiniciou, revogou, expirou antes), descarta o do cache, pede outro e tenta uma única vez.
func (c *Client) WithClientToken(ctx context.Context, inst app.Institution, scope string, fn func(token string) error) error {
	token, err := c.ClientCredentialsToken(ctx, inst, scope)
	if err != nil {
		return err
	}
	err = fn(token)
	var te *TransmitterError
	if !errors.As(err, &te) || te.Status != http.StatusUnauthorized {
		return err
	}
	c.cfg.Log.InfoContext(ctx, "token de aplicação recusado; pedindo outro", "institution", inst.ID, "scope", scope)
	key := string(inst.ID) + "|" + scope
	c.mu.Lock()
	if c.appTokens[key].token == token {
		delete(c.appTokens, key)
	}
	c.mu.Unlock()
	token, err = c.ClientCredentialsToken(ctx, inst, scope)
	if err != nil {
		return err
	}
	return fn(token)
}

// Exchange faz uma chamada autenticada a uma API do Open Finance (mTLS + token + headers FAPI).
func (c *Client) Exchange(ctx context.Context, inst app.Institution, api, method, rawURL, token string, body any, headers map[string]string, out any) error {
	return c.call(ctx, inst, api, func(ctx context.Context) error {
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				return err
			}
			reader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, rawURL, reader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return c.do(ctx, c.mtls, inst, api, req, out)
	})
}

// PostForm envia um formulário pelo canal mTLS.
func (c *Client) PostForm(ctx context.Context, inst app.Institution, api, rawURL string, form url.Values, out any) error {
	return c.call(ctx, inst, api, func(ctx context.Context) error {
		req, _ := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		return c.do(ctx, c.mtls, inst, api, req, out)
	})
}

// ValidateIDToken confere assinatura (JWKS do banco), iss, aud, nonce, sub/iat/exp.
func (c *Client) ValidateIDToken(ctx context.Context, inst app.Institution, idToken, nonce string) error {
	d, err := c.Discovery(ctx, inst)
	if err != nil {
		return err
	}
	claims, err := security.VerifyPS256(idToken, c.bankKey(ctx, inst), security.VerifyOptions{
		Issuer: d.Issuer, Audience: c.cfg.ClientID, RequiredClaims: []string{"sub", "iat", "exp"},
		AllowedTypes: []string{"JWT", ""}, Now: c.now(),
	})
	if err != nil {
		return shared.InvalidAuthorization("id_token inválido: %v", err)
	}
	if claims.String("nonce") != nonce {
		return shared.InvalidAuthorization("id_token com nonce divergente")
	}
	return nil
}

// RequireBoundToUs é o RFC 8705 do lado do cliente: o token recebido precisa estar preso ao NOSSO certificado.
// Se o banco emitir um token sem binding, ou para outro certificado, a jornada é abortada.
func (c *Client) RequireBoundToUs(ctx context.Context, inst app.Institution, accessToken string) error {
	if strings.Count(accessToken, ".") != 2 {
		// Token opaco: só o banco consegue checar o binding (ele faz isso a cada chamada).
		c.cfg.Log.InfoContext(ctx, "access token opaco: binding conferido apenas pela transmissora", "institution", inst.ID)
		return nil
	}
	d, err := c.Discovery(ctx, inst)
	if err != nil {
		return err
	}
	claims, err := security.VerifyPS256(accessToken, c.bankKey(ctx, inst), security.VerifyOptions{
		Issuer: d.Issuer, RequiredClaims: []string{"exp", "cnf"}, AllowedTypes: []string{"JWT", "at+jwt", ""}, Now: c.now(),
	})
	if err != nil {
		return shared.InvalidAuthorization("access token inválido: %v", err)
	}
	thumb, _ := claims.Object("cnf")["x5t#S256"].(string)
	if thumb != c.ownThumbprint {
		return shared.InvalidAuthorization("Access token não está vinculado ao certificado do OFCI (cnf.x5t#S256 = %s)", thumb)
	}
	return nil
}

// errorCode lê o código de erro de um corpo OAuth ({"error":...}) ou do envelope OFB ({"errors":[{"code":...}]}).
func errorCode(body []byte) string { c, _ := errorDetail(body); return c }

func errorDetail(body []byte) (code, detail string) {
	var b struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
		Errors      []struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &b) != nil {
		return "", ""
	}
	if b.Error != "" {
		return b.Error, b.Description
	}
	if len(b.Errors) > 0 {
		return b.Errors[0].Code, b.Errors[0].Detail
	}
	return "", ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
