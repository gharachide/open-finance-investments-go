package mock

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"

	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/pki"
	"github.com/gharachide/open-finance-investments-go/internal/security"
)

const (
	parTTL   = 5 * time.Minute
	codeTTL  = 60 * time.Second
	tokenTTL = 15 * time.Minute
)

type pushedRequest struct {
	bank, clientID, redirectURI, state, nonce, codeChallenge, consentID, scope string
	expiresAt                                                                  time.Time
}

type authCode struct {
	req       pushedRequest
	expiresAt time.Time
}

// issuedToken é o estado de um access/refresh token. cnf é o x5t#S256 do certificado (RFC 8705).
type issuedToken struct {
	clientID, bank, scope, cnf, consentID string
	expiresAt                             time.Time
}

// ---------- registro de clientes (JWKS buscado no jwks_uri, com recarga para kid desconhecido) ----------

type registeredClient struct {
	id string
	ClientRegistration
}

type registry struct {
	clients map[string]registeredClient
	mu      sync.Mutex
	cache   map[string]jose.JSONWebKeySet
	http    *http.Client
}

func newRegistry(c map[string]ClientRegistration) *registry {
	r := &registry{clients: map[string]registeredClient{}, cache: map[string]jose.JSONWebKeySet{}, http: &http.Client{Timeout: 5 * time.Second}}
	for id, reg := range c {
		r.clients[id] = registeredClient{id, reg}
	}
	return r
}

func (r *registry) find(id string) (registeredClient, bool) {
	c, ok := r.clients[id]
	return c, ok
}

func (r *registry) resolver(c registeredClient) security.KeyResolver {
	return func(kid string) (any, error) {
		r.mu.Lock()
		set, ok := r.cache[c.id]
		r.mu.Unlock()
		if ok {
			if k := set.Key(kid); len(k) > 0 {
				return k[0].Key, nil
			}
		}
		resp, err := r.http.Get(c.JWKSURI)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var fresh jose.JSONWebKeySet
		if err := json.NewDecoder(resp.Body).Decode(&fresh); err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.cache[c.id] = fresh
		r.mu.Unlock()
		if k := fresh.Key(kid); len(k) > 0 {
			return k[0].Key, nil
		}
		return nil, fmt.Errorf("kid %q desconhecido", kid)
	}
}

// verifyAssertion autentica o cliente em duas camadas, como no FAPI-BR:
//  1. certificado mTLS com o CNPJ registrado do cliente (OID 2.16.76.1.3.3);
//  2. client_assertion (private_key_jwt, RFC 7523) assinado com a chave do JWKS do cliente.
func (s *Server) verifyAssertion(bank string, form url.Values, audience string, cert *x509.Certificate) (registeredClient, *ofbError) {
	c, e := s.doVerifyAssertion(form, audience, cert)
	if e != nil {
		s.reject(bank, e.code, e.detail)
	}
	return c, e
}

func (s *Server) doVerifyAssertion(form url.Values, audience string, cert *x509.Certificate) (registeredClient, *ofbError) {
	if cert == nil {
		return registeredClient{}, invalidClient("Certificado de cliente (mTLS) ausente")
	}
	assertion := form.Get("client_assertion")
	if form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || assertion == "" {
		return registeredClient{}, invalidClient("client_assertion ausente: autenticação deve ser private_key_jwt")
	}
	unverified, err := security.UnverifiedClaims(assertion)
	if err != nil {
		return registeredClient{}, invalidClient("JWT malformado")
	}
	c, ok := s.clients.find(unverified.String("iss"))
	if !ok {
		return c, invalidClient("Cliente " + unverified.String("iss") + " desconhecido")
	}
	if cnpj, _ := pki.CNPJ(cert); cnpj != c.CNPJ {
		return c, invalidClient(fmt.Sprintf("Certificado de outro CNPJ (%s) não pode autenticar %s", cnpj, c.id))
	}
	claims, err := security.VerifyPS256(assertion, s.clients.resolver(c), security.VerifyOptions{
		Audience: audience, RequiredClaims: []string{"exp", "jti"}, Now: s.cfg.Now(), Leeway: time.Second,
	})
	if err != nil {
		return c, invalidClient("Assinatura ou claims inválidas: " + err.Error())
	}
	if claims.String("sub") != c.id {
		return c, invalidClient("sub deve ser igual ao client_id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	jti := claims.String("jti")
	if _, used := s.usedJTIs[jti]; used {
		return c, invalidClient("jti reutilizado")
	}
	s.usedJTIs[jti] = s.now()
	for k, at := range s.usedJTIs {
		if at.Before(s.now().Add(-10 * time.Minute)) {
			delete(s.usedJTIs, k)
		}
	}
	return c, nil
}

// par recebe a autorização via PAR (RFC 9126): request object assinado, PKCE S256 obrigatório.
func (s *Server) par(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	_ = r.ParseForm()
	c, e := s.verifyAssertion(b.ID, r.PostForm, s.issuer(b.ID), clientCertificate(r))
	if e != nil {
		s.writeErr(w, e)
		return
	}
	ro := r.PostForm.Get("request")
	if ro == "" {
		s.writeErr(w, invalidRequest("PAR exige request object assinado"))
		return
	}
	claims, err := security.VerifyPS256(ro, s.clients.resolver(c), security.VerifyOptions{
		Audience: s.issuer(b.ID), RequiredClaims: []string{"exp"}, Now: s.cfg.Now(), Leeway: time.Second,
	})
	if err != nil {
		s.writeErr(w, invalidRequest("request object inválido: "+err.Error()))
		return
	}
	if claims.String("client_id") != c.id {
		s.writeErr(w, invalidRequest("client_id divergente"))
		return
	}
	scopes := strings.Fields(claims.String("scope"))
	var consentID string
	for _, sc := range scopes {
		if after, ok := strings.CutPrefix(sc, "consent:"); ok {
			consentID = after
		}
	}
	switch {
	case !slices.Contains(c.RedirectURIs, claims.String("redirect_uri")):
		e = invalidRequest("redirect_uri não registrado")
	case claims.String("response_type") != "code":
		e = invalidRequest("response_type deve ser code")
	case claims.String("code_challenge_method") != "S256":
		e = invalidRequest("PKCE S256 é obrigatório")
	case consentID == "":
		e = invalidRequest("scope deve conter consent:{consentId}")
	case !slices.Contains(scopes, "openid"):
		e = invalidRequest("scope deve conter openid")
	case claims.String("state") == "" || claims.String("nonce") == "" || claims.String("code_challenge") == "":
		e = invalidRequest("state, nonce e code_challenge são obrigatórios")
	}
	if e != nil {
		s.writeErr(w, e)
		return
	}
	mc, e := s.getConsent0(b.ID, c.id, consentID)
	if e == nil && mc.Status != statusAwaiting {
		e = invalidRequest("Consentimento não está aguardando autorização")
	}
	if e != nil {
		s.writeErr(w, e)
		return
	}
	uri := "urn:ietf:params:oauth:request_uri:" + uuid.NewString()
	s.mu.Lock()
	s.pushed[uri] = pushedRequest{b.ID, c.id, claims.String("redirect_uri"), claims.String("state"), claims.String("nonce"),
		claims.String("code_challenge"), consentID, claims.String("scope"), s.now().Add(parTTL)}
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"request_uri": uri, "expires_in": int(parTTL.Seconds())})
}

func (s *Server) pushedRequest(bank, clientID, uri string) (pushedRequest, *ofbError) {
	if _, ok := s.clients.find(clientID); !ok {
		return pushedRequest{}, invalidClient("Cliente desconhecido")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pushed[uri]
	if !ok || p.bank != bank || p.clientID != clientID || p.expiresAt.Before(s.now()) {
		return p, invalidRequest("request_uri inválido ou expirado")
	}
	return p, nil
}

var permissionLabels = map[string]string{
	"ACCOUNTS_READ": "Dados das contas", "ACCOUNTS_BALANCES_READ": "Saldos", "ACCOUNTS_TRANSACTIONS_READ": "Extrato de transações",
	"ACCOUNTS_OVERDRAFT_LIMITS_READ": "Limites de cheque especial", "CUSTOMERS_PERSONAL_IDENTIFICATIONS_READ": "Dados cadastrais",
	"BANK_FIXED_INCOMES_READ": "Renda fixa bancária (CDB, LCI, LCA)", "CREDIT_FIXED_INCOMES_READ": "Renda fixa de crédito (debêntures, CRI, CRA)",
	"TREASURE_TITLES_READ": "Títulos do Tesouro Direto", "FUNDS_READ": "Fundos de investimento", "VARIABLE_INCOMES_READ": "Renda variável (ações)",
}

var consentPage = template.Must(template.New("p").Parse(`<!DOCTYPE html>
<html lang="pt-BR"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Bank}} · Autorizar compartilhamento</title>
<style>
body{font-family:system-ui,sans-serif;background:#f4f5f7;margin:0;display:grid;place-items:center;min-height:100vh;color:#1d2433}
main{background:#fff;max-width:440px;width:100%;padding:32px;border-radius:16px;box-shadow:0 8px 32px rgba(0,0,0,.08)}
h1{font-size:20px;margin:0 0 4px}.muted{color:#5b6478;font-size:14px}ul{padding-left:20px;line-height:1.7}
.actions{display:flex;gap:12px;margin-top:24px}button{flex:1;padding:12px;border-radius:10px;font-size:15px;cursor:pointer;border:0}
.ok{background:#1b6b4a;color:#fff}.no{background:#e9ebf0;color:#1d2433}
</style></head><body><main>
<p class="muted">{{.Bank}} · Open Finance Brasil (simulado)</p>
<h1><strong>{{.Client}}</strong> quer acessar seus dados</h1>
<p class="muted">CPF {{.CPF}} · {{.Validity}}</p>
<ul>{{range .Items}}<li>{{.}}</li>{{end}}</ul>
<form method="post" action="{{.Action}}">
<input type="hidden" name="client_id" value="{{.Client}}"><input type="hidden" name="request_uri" value="{{.RequestURI}}">
<div class="actions"><button class="no" name="decision" value="reject">Recusar</button>
<button class="ok" name="decision" value="approve">Autorizar</button></div>
</form></main></body></html>`))

// authorizePage é a tela em que o "cliente do banco" revisa e autoriza o compartilhamento.
func (s *Server) authorizePage(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	p, e := s.pushedRequest(b.ID, r.URL.Query().Get("client_id"), r.URL.Query().Get("request_uri"))
	if e != nil {
		s.writeErr(w, e)
		return
	}
	mc, e := s.getConsent0(b.ID, p.clientID, p.consentID)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	var items []string
	for _, perm := range mc.Permissions {
		if perm != "RESOURCES_READ" {
			items = append(items, cmpOr(permissionLabels[perm], perm))
		}
	}
	validity := "prazo indeterminado"
	if mc.ExpirationDateTime != nil {
		validity = "válido até " + mc.ExpirationDateTime.Format(time.DateOnly)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = consentPage.Execute(w, map[string]any{
		"Bank": b.Name, "Client": p.clientID, "CPF": "***." + mc.CPF[3:6] + "." + mc.CPF[6:9] + "-**", "Validity": validity,
		"Items": items, "Action": s.cfg.FrontChannelBaseURL + "/" + b.ID + "/auth/authorize/decision", "RequestURI": r.URL.Query().Get("request_uri"),
	})
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	_ = r.ParseForm()
	uri := r.PostForm.Get("request_uri")
	p, e := s.pushedRequest(b.ID, r.PostForm.Get("client_id"), uri)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	s.mu.Lock()
	delete(s.pushed, uri)
	s.mu.Unlock()
	redirect, _ := url.Parse(p.redirectURI)
	q := redirect.Query()
	if r.PostForm.Get("decision") == "approve" {
		if e := s.updateConsent(p.consentID, func(c *mockConsent) *ofbError {
			if c.Status != statusAwaiting {
				return invalidRequest("Consentimento não está aguardando autorização")
			}
			c.Status, c.StatusUpdateDateTime = statusAuthorised, s.now()
			return nil
		}); e != nil {
			s.writeErr(w, e)
			return
		}
		code := uuid.NewString()
		s.mu.Lock()
		s.codes[code] = authCode{p, s.now().Add(codeTTL)}
		s.mu.Unlock()
		q.Set("code", code)
	} else {
		_ = s.updateConsent(p.consentID, func(c *mockConsent) *ofbError { c.reject(s.now(), "USER", "CUSTOMER_MANUALLY_REJECTED"); return nil })
		q.Set("error", "access_denied")
		q.Set("error_description", "Usuário recusou o compartilhamento")
	}
	q.Set("state", p.state)
	q.Set("iss", s.issuer(b.ID))
	redirect.RawQuery = q.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

// token: client_credentials, authorization_code e refresh_token, sempre com mTLS + private_key_jwt.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	_ = r.ParseForm()
	cert := clientCertificate(r)
	c, e := s.verifyAssertion(b.ID, r.PostForm, s.issuer(b.ID), cert)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	cnf := pki.Thumbprint(cert)
	var (
		access, refresh, idToken, scope string
	)
	switch r.PostForm.Get("grant_type") {
	case "client_credentials":
		scope = cmpOr(r.PostForm.Get("scope"), "consents")
		for _, sc := range strings.Fields(scope) {
			if sc != "consents" && sc != "resources" {
				s.writeErr(w, invalidRequest("Escopo não permitido"))
				return
			}
		}
		access = s.issueAccess(issuedToken{clientID: c.id, bank: b.ID, scope: scope, cnf: cnf, expiresAt: s.now().Add(tokenTTL)})
	case "authorization_code":
		s.mu.Lock()
		code, ok := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		s.mu.Unlock()
		switch {
		case !ok:
			e = invalidGrant("code inválido ou já utilizado")
		case code.expiresAt.Before(s.now()):
			e = invalidGrant("code expirado")
		case code.req.clientID != c.id || code.req.bank != b.ID:
			e = invalidGrant("code emitido para outro cliente")
		case r.PostForm.Get("redirect_uri") != code.req.redirectURI:
			e = invalidGrant("redirect_uri divergente")
		case r.PostForm.Get("code_verifier") == "":
			e = invalidGrant("code_verifier ausente")
		case auth.S256(r.PostForm.Get("code_verifier")) != code.req.codeChallenge:
			s.reject(b.ID, "pkce_mismatch", "code_verifier não confere com o code_challenge")
			e = invalidGrant("PKCE: code_verifier não confere")
		}
		if e != nil {
			s.writeErr(w, e)
			return
		}
		mc, e := s.getConsent0(b.ID, c.id, code.req.consentID)
		if e != nil {
			s.writeErr(w, e)
			return
		}
		scope = code.req.scope
		t := issuedToken{clientID: c.id, bank: b.ID, scope: scope, cnf: cnf, consentID: mc.ConsentID, expiresAt: s.now().Add(tokenTTL)}
		access, refresh = s.issueAccess(t), s.issueRefresh(t)
		idToken = s.idToken(b.ID, c.id, mc.CPF, code.req.nonce)
	case "refresh_token":
		s.mu.Lock()
		prev, ok := s.refresh[r.PostForm.Get("refresh_token")]
		delete(s.refresh, r.PostForm.Get("refresh_token")) // rotação: cada refresh_token vale uma vez
		s.mu.Unlock()
		if !ok || prev.clientID != c.id || prev.bank != b.ID {
			s.writeErr(w, invalidGrant("refresh_token inválido"))
			return
		}
		if prev.cnf != cnf {
			s.reject(b.ID, "refresh_token_cnf_mismatch", "refresh_token apresentado com outro certificado")
			s.writeErr(w, invalidGrant("refresh_token vinculado a outro certificado"))
			return
		}
		mc, e := s.getConsent0(b.ID, c.id, prev.consentID)
		if e != nil || mc.Status != statusAuthorised {
			s.writeErr(w, invalidGrant("Consentimento não está autorizado"))
			return
		}
		scope = prev.scope
		t := issuedToken{clientID: c.id, bank: b.ID, scope: scope, cnf: cnf, consentID: prev.consentID, expiresAt: s.now().Add(tokenTTL)}
		access, refresh = s.issueAccess(t), s.issueRefresh(t)
		idToken = s.idToken(b.ID, c.id, mc.CPF, "")
	default:
		s.writeErr(w, oauthErr(http.StatusBadRequest, "unsupported_grant_type", "grant_type não suportado"))
		return
	}
	out := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(tokenTTL.Seconds()), "scope": scope}
	if refresh != "" {
		out["refresh_token"] = refresh
	}
	if idToken != "" {
		out["id_token"] = idToken
	}
	writeJSON(w, http.StatusOK, out)
}

// issueAccess emite um JWT assinado pelo banco com cnf.x5t#S256: só vale na mesma conexão mTLS (mesmo certificado).
func (s *Server) issueAccess(t issuedToken) string {
	claims := security.Claims{
		"iss": s.issuer(t.bank), "sub": cmpOr(t.consentID, t.clientID), "client_id": t.clientID, "scope": t.scope,
		"jti": uuid.NewString(), "iat": s.now().Unix(), "exp": t.expiresAt.Unix(), "cnf": map[string]string{"x5t#S256": t.cnf},
	}
	if t.consentID != "" {
		claims["consent_id"] = t.consentID
	}
	jwt, err := security.SignPS256(s.keys[t.bank], "at+jwt", claims)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.access[jwt] = t
	s.mu.Unlock()
	return jwt
}

func (s *Server) issueRefresh(t issuedToken) string {
	r := auth.RandomToken(43)
	s.mu.Lock()
	s.refresh[r] = t
	s.mu.Unlock()
	return r
}

func (s *Server) idToken(bank, clientID, cpf, nonce string) string {
	c := security.Claims{"iss": s.issuer(bank), "sub": nameUUID(bank + ":" + cpf), "aud": clientID,
		"iat": s.now().Unix(), "exp": s.now().Add(tokenTTL).Unix()}
	if nonce != "" {
		c["nonce"] = nonce
	}
	jwt, err := security.SignPS256(s.keys[bank], "JWT", c)
	if err != nil {
		panic(err)
	}
	return jwt
}

// requireBound é o coração do RFC 8705: o thumbprint do certificado da conexão precisa bater com o cnf do token.
func (s *Server) requireBound(bank string, r *http.Request) (issuedToken, *ofbError) {
	raw := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	s.mu.Lock()
	t, ok := s.access[raw]
	s.mu.Unlock()
	if !ok || t.bank != bank || !t.expiresAt.After(s.now()) {
		return t, fail(http.StatusUnauthorized, "UNAUTHORISED", "Token inválido ou expirado")
	}
	cert := clientCertificate(r)
	if cert == nil {
		s.reject(bank, "missing_client_certificate", "Token apresentado sem certificado de cliente")
		return t, fail(http.StatusUnauthorized, "UNAUTHORISED", "Certificado de cliente ausente")
	}
	if pki.Thumbprint(cert) != t.cnf {
		s.reject(bank, "token_cnf_mismatch", "Token vinculado a outro certificado (possível token roubado)")
		return t, fail(http.StatusUnauthorized, "UNAUTHORISED", "Token vinculado a outro certificado (RFC 8705)")
	}
	return t, nil
}

func (s *Server) requireClientToken(bank string, r *http.Request, scope string) (issuedToken, *ofbError) {
	t, e := s.requireBound(bank, r)
	if e == nil && !slices.Contains(strings.Fields(t.scope), scope) {
		e = fail(http.StatusForbidden, "FORBIDDEN", "Escopo "+scope+" ausente")
	}
	return t, e
}

// requireConsent valida o token de um consentimento, o certificado e, se informados, a permissão e o escopo.
func (s *Server) requireConsent(bank string, r *http.Request, permission, scope string) (mockConsent, *ofbError) {
	t, e := s.requireBound(bank, r)
	if e != nil {
		return mockConsent{}, e
	}
	if scope != "" && !slices.Contains(strings.Fields(t.scope), scope) {
		return mockConsent{}, fail(http.StatusForbidden, "FORBIDDEN", "O token não tem o escopo "+scope)
	}
	if t.consentID == "" {
		return mockConsent{}, fail(http.StatusForbidden, "FORBIDDEN", "Token sem consentimento associado")
	}
	c, e := s.getConsent0(bank, t.clientID, t.consentID)
	if e != nil {
		return c, e
	}
	switch c.Status {
	case statusRejected:
		return c, fail(http.StatusUnauthorized, "CONSENTIMENTO_EM_STATUS_REJEITADO", "Consentimento rejeitado")
	case statusAwaiting:
		return c, fail(http.StatusUnauthorized, "CONSENTIMENTO_PENDENTE_AUTORIZACAO", "Consentimento pendente")
	}
	if permission != "" && !slices.Contains(c.Permissions, permission) {
		return c, fail(http.StatusForbidden, "FORBIDDEN", "O consentimento não possui a permissão "+permission)
	}
	return c, nil
}

func (s *Server) revokeTokens(consentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.access {
		if t.consentID == consentID {
			delete(s.access, k)
		}
	}
	for k, t := range s.refresh {
		if t.consentID == consentID {
			delete(s.refresh, k)
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
