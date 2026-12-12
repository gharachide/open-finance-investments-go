package ofb

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// ConsentGateway conduz a jornada de consentimento no perfil FAPI-BR:
//  1. POST /consents com token de client_credentials (mTLS + private_key_jwt);
//  2. PAR com request object assinado (PKCE S256 + nonce + state), via alias mTLS;
//  3. troca do code por tokens, validando id_token e o binding do access token ao certificado;
//  4. renovação (/extends), consulta e revogação.
type ConsentGateway struct {
	C      *Client
	Tokens *ConsentTokens
}

var _ app.ConsentGateway = (*ConsentGateway)(nil)

func consentsURL(inst app.Institution) string { return inst.APIBaseURL + "/consents/v3/consents" }

func (g *ConsentGateway) CreateConsent(ctx context.Context, inst app.Institution, r app.ConsentCreation) (app.RemoteConsent, error) {
	var body consentRequest
	body.Data.LoggedUser = loggedUser{document{r.Owner.Value(), "CPF"}}
	body.Data.Permissions = r.Permissions.Strings()
	body.Data.ExpirationDateTime = r.ExpiresAt.UTC().Truncate(time.Second).Format(time.RFC3339)
	var out envelope[consentDTO]
	err := g.C.WithClientToken(ctx, inst, "consents", func(token string) error {
		return g.C.Exchange(ctx, inst, "consents:create", http.MethodPost, consentsURL(inst), token, body, nil, &out)
	})
	if err != nil {
		return app.RemoteConsent{}, err
	}
	return out.Data.toRemote(), nil
}

func (g *ConsentGateway) FetchConsent(ctx context.Context, inst app.Institution, externalID string) (app.RemoteConsent, error) {
	var out envelope[consentDTO]
	err := g.C.WithClientToken(ctx, inst, "consents", func(token string) error {
		return g.C.Exchange(ctx, inst, "consents:get", http.MethodGet, consentsURL(inst)+"/"+url.PathEscape(externalID), token, nil, nil, &out)
	})
	return out.Data.toRemote(), err
}

func (g *ConsentGateway) RevokeConsent(ctx context.Context, inst app.Institution, externalID string) error {
	return g.C.WithClientToken(ctx, inst, "consents", func(token string) error {
		return g.C.Exchange(ctx, inst, "consents:delete", http.MethodDelete, consentsURL(inst)+"/"+url.PathEscape(externalID), token, nil, nil, nil)
	})
}

// AuthorizationURL pede um escopo por API de dados, como na especificação: o token só abre o que foi consentido.
func (g *ConsentGateway) AuthorizationURL(ctx context.Context, inst app.Institution, c consent.Consent, s auth.Session) (*url.URL, error) {
	scopes := []string{"openid", "consent:" + c.ExternalID, "accounts", "resources"}
	for _, p := range investment.ReadableWith(c.Permissions) {
		scopes = append(scopes, p.Scope())
	}
	d, err := g.C.Discovery(ctx, inst)
	if err != nil {
		return nil, err
	}
	requestObject, err := g.C.jwts.RequestObject(d.Issuer, map[string]string{
		"response_type": "code", "redirect_uri": g.C.cfg.RedirectURI, "scope": strings.Join(scopes, " "),
		"state": s.State, "nonce": s.Nonce, "code_challenge": s.PKCE.Challenge(), "code_challenge_method": s.PKCE.Method(),
	})
	if err != nil {
		return nil, err
	}
	assertion, err := g.C.jwts.ClientAssertion(d.Issuer)
	if err != nil {
		return nil, err
	}
	var par struct {
		RequestURI string `json:"request_uri"`
	}
	form := url.Values{"client_id": {g.C.cfg.ClientID}, "request": {requestObject},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {assertion}}
	if err := g.C.PostForm(ctx, inst, "par", d.mtlsPAR(), form, &par); err != nil {
		return nil, err
	}
	u, err := url.Parse(d.AuthorizationEndpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("client_id", g.C.cfg.ClientID)
	q.Set("request_uri", par.RequestURI)
	u.RawQuery = q.Encode()
	return u, nil
}

func (g *ConsentGateway) ExchangeCode(ctx context.Context, inst app.Institution, code string, s auth.Session) (auth.TokenSet, error) {
	tr, err := g.C.RequestToken(ctx, inst, "authorization_code", url.Values{
		"code": {code}, "redirect_uri": {g.C.cfg.RedirectURI}, "code_verifier": {s.PKCE.CodeVerifier},
	})
	if err != nil {
		return auth.TokenSet{}, err
	}
	if tr.IDToken == "" {
		return auth.TokenSet{}, shared.InvalidAuthorization("A transmissora não devolveu id_token")
	}
	if err := g.C.ValidateIDToken(ctx, inst, tr.IDToken, s.Nonce); err != nil {
		return auth.TokenSet{}, err
	}
	if err := g.C.RequireBoundToUs(ctx, inst, tr.AccessToken); err != nil {
		return auth.TokenSet{}, err
	}
	return auth.TokenSet{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken,
		ExpiresAt: g.C.now().Add(time.Duration(tr.ExpiresIn) * time.Second), Scope: tr.Scope}, nil
}

func (g *ConsentGateway) ExtendConsent(ctx context.Context, inst app.Institution, c consent.Consent, newExp time.Time, cust app.CustomerContext) (app.RemoteConsent, error) {
	token, err := g.Tokens.ForConsent(ctx, inst, c)
	if err != nil {
		return app.RemoteConsent{}, err
	}
	var body extendRequest
	body.Data.ExpirationDateTime = newExp.UTC().Truncate(time.Second).Format(time.RFC3339)
	body.Data.LoggedUser = loggedUser{document{c.Owner.Value(), "CPF"}}
	var out envelope[consentDTO]
	err = g.C.Exchange(ctx, inst, "consents:extend", http.MethodPost, consentsURL(inst)+"/"+url.PathEscape(c.ExternalID)+"/extends",
		token, body, map[string]string{"x-fapi-customer-ip-address": cust.IPAddress, "x-customer-user-agent": cust.UserAgent}, &out)
	return out.Data.toRemote(), err
}

func (d consentDTO) toRemote() app.RemoteConsent {
	var perms []consent.Permission
	for _, p := range d.Permissions {
		if pp, ok := consent.ParsePermission(p); ok {
			perms = append(perms, pp)
		}
	}
	rc := app.RemoteConsent{ExternalID: d.ConsentID, Status: consent.Status(d.Status), Permissions: consent.NewPermissionSet(perms...)}
	if t, err := time.Parse(time.RFC3339, d.ExpirationDateTime); err == nil {
		rc.ExpiresAt = &t
	}
	if d.Rejection != nil {
		rc.Rejection = &consent.Rejection{Reason: consent.ParseRejectionReason(d.Rejection.Reason.Code), RejectedBy: consent.ParseRejectedBy(d.Rejection.RejectedBy)}
	}
	return rc
}

// ConsentTokens devolve um token válido para o consentimento, renovando com refresh_token (com rotação)
// quando expira. Várias requisições (e várias réplicas) podem achar o token expirado ao mesmo tempo: o Lock
// por consentimento garante que só uma renove; as outras releem o cofre e reusam o resultado.
type ConsentTokens struct {
	C     *Client
	Vault app.TokenVault
	// Lock: nil = lock do processo (só serve com uma réplica).
	Lock      app.RefreshLock
	localLock app.LocalRefreshLock
}

func (t *ConsentTokens) lock() app.RefreshLock {
	if t.Lock != nil {
		return t.Lock
	}
	return &t.localLock
}

func (t *ConsentTokens) ForConsent(ctx context.Context, inst app.Institution, c consent.Consent) (string, error) {
	current, err := t.Vault.Find(ctx, c.ID)
	if err != nil {
		return "", err
	}
	if current == nil {
		return "", shared.NotActive("Sem tokens para o consentimento %s", c.ID)
	}
	if !current.IsExpired(t.C.now()) {
		return current.AccessToken, nil
	}
	var (
		token   string
		outcome = "error"
		waiting = time.Now()
	)
	err = t.lock().WithLock(ctx, c.ID, func(ctx context.Context) error {
		if m := t.C.cfg.Metrics; m != nil {
			m.TokenRefreshLockWait.Observe(time.Since(waiting).Seconds())
		}
		var err error
		token, outcome, err = t.refresh(ctx, inst, c)
		return err
	})
	if m := t.C.cfg.Metrics; m != nil {
		m.TokenRefreshes.WithLabelValues(string(inst.ID), outcome).Inc()
	}
	return token, err
}

// refresh roda com o lock do consentimento: relê o cofre (outra requisição ou réplica pode ter acabado de
// renovar) e só então usa o refresh_token.
func (t *ConsentTokens) refresh(ctx context.Context, inst app.Institution, c consent.Consent) (token, outcome string, err error) {
	token, err = t.renew(ctx, inst, c, &outcome)
	return token, outcome, err
}

func (t *ConsentTokens) renew(ctx context.Context, inst app.Institution, c consent.Consent, outcome *string) (string, error) {
	*outcome = "error"
	latest, err := t.Vault.Find(ctx, c.ID)
	if err != nil {
		return "", err
	}
	if latest == nil {
		return "", shared.NotActive("Sem tokens para o consentimento %s", c.ID)
	}
	if !latest.IsExpired(t.C.now()) {
		*outcome = "reused" // outra requisição ou réplica renovou enquanto esperávamos o lock
		return latest.AccessToken, nil
	}
	if latest.RefreshToken == "" {
		return "", shared.NotActive("Token expirado e sem refresh_token")
	}
	tr, err := t.C.RequestToken(ctx, inst, "refresh_token", url.Values{"refresh_token": {latest.RefreshToken}})
	if err != nil {
		var te *TransmitterError
		if errors.As(err, &te) && te.Status == http.StatusBadRequest && te.Code == "invalid_grant" {
			*outcome = "rejected"
			return "", errors.Join(app.ErrConsentRejectedAtTransmitter, err)
		}
		return "", err
	}
	if err := t.C.RequireBoundToUs(ctx, inst, tr.AccessToken); err != nil {
		return "", err
	}
	renewed := auth.TokenSet{AccessToken: tr.AccessToken, RefreshToken: firstNonEmpty(tr.RefreshToken, latest.RefreshToken),
		ExpiresAt: t.C.now().Add(time.Duration(tr.ExpiresIn) * time.Second), Scope: firstNonEmpty(tr.Scope, latest.Scope)}
	if err := t.Vault.Store(ctx, c.ID, renewed); err != nil {
		return "", err
	}
	t.C.cfg.Log.InfoContext(ctx, "token do consentimento renovado via refresh_token", "consent_id", c.ID.String())
	*outcome = "renewed"
	return renewed.AccessToken, nil
}
