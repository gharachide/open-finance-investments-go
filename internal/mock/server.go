// Package mock é a transmissora simulada: dois bancos fictícios (Banco A e Banco B) e um Diretório de
// participantes, com as mesmas regras de segurança do FAPI-BR (mTLS obrigatório, PAR, PKCE, private_key_jwt,
// tokens vinculados ao certificado) e falhas injetáveis que um sandbox não deixa provocar.
//
// Nada aqui fala com instituições reais nem usa credenciais reais.
package mock

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/gharachide/open-finance-investments-go/internal/observability"
	"github.com/gharachide/open-finance-investments-go/internal/security"
)

// Bank é um banco simulado.
type Bank struct {
	ID, Name, CompeCode, CNPJ string
}

func (b Bank) urnPrefix() string { return "urn:" + strings.ReplaceAll(b.ID, "-", "") }

// DefaultBanks são os bancos da demo.
var DefaultBanks = []Bank{
	{ID: "banco-a", Name: "Banco A", CompeCode: "901", CNPJ: "11222333000181"},
	{ID: "banco-b", Name: "Banco B", CompeCode: "902", CNPJ: "22333444000172"},
}

// ClientRegistration é uma instituição receptora registrada no Diretório.
type ClientRegistration struct {
	JWKSURI      string
	RedirectURIs []string
	CNPJ         string // esperado no otherName 2.16.76.1.3.3 do certificado
}

type Config struct {
	Banks []Bank
	// IssuerBaseURL: base do issuer, da descoberta OIDC, do JWKS e do Diretório (ex.: http://127.0.0.1:8080/mock).
	IssuerBaseURL string
	// FrontChannelBaseURL: base que o NAVEGADOR do usuário enxerga (tela de autorização). Padrão: IssuerBaseURL.
	FrontChannelBaseURL string
	// MTLSBaseURL: base do back-channel com mTLS (PAR, token e APIs).
	MTLSBaseURL string
	Clients     map[string]ClientRegistration
	Metrics     *observability.Metrics
	Log         *slog.Logger
	Now         func() time.Time
}

// Server guarda todo o estado em memória (como o mock do Kotlin): reiniciar = bancos zerados.
type Server struct {
	cfg     Config
	banks   map[string]Bank
	keys    map[string]*security.SigningKey
	clients *registry

	mu          sync.Mutex
	consents    map[string]*mockConsent
	pushed      map[string]pushedRequest
	codes       map[string]authCode
	access      map[string]issuedToken
	refresh     map[string]issuedToken
	usedJTIs    map[string]time.Time
	unavailable map[string]bool
}

func New(cfg Config) (*Server, error) {
	if len(cfg.Banks) == 0 {
		cfg.Banks = DefaultBanks
	}
	if cfg.FrontChannelBaseURL == "" {
		cfg.FrontChannelBaseURL = cfg.IssuerBaseURL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	s := &Server{
		cfg: cfg, banks: map[string]Bank{}, keys: map[string]*security.SigningKey{}, clients: newRegistry(cfg.Clients),
		consents: map[string]*mockConsent{}, pushed: map[string]pushedRequest{}, codes: map[string]authCode{},
		access: map[string]issuedToken{}, refresh: map[string]issuedToken{}, usedJTIs: map[string]time.Time{}, unavailable: map[string]bool{},
	}
	for _, b := range cfg.Banks {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		s.banks[b.ID] = b
		s.keys[b.ID] = &security.SigningKey{Private: k, KeyID: b.ID + "-" + uuid.NewString()}
	}
	return s, nil
}

func (s *Server) now() time.Time            { return s.cfg.Now().UTC().Truncate(time.Second) }
func (s *Server) issuer(bank string) string { return s.cfg.IssuerBaseURL + "/" + bank }
func (s *Server) mtls(bank string) string   { return s.cfg.MTLSBaseURL + "/" + bank }

// PublicHandler serve o front-channel: Diretório, descoberta OIDC, JWKS, tela de autorização e ações "do app do banco".
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /directory/participants", s.participants)
	mux.HandleFunc("GET /{bank}/.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET /{bank}/auth/jwks", s.jwks)
	mux.HandleFunc("GET /{bank}/auth/authorize", s.authorizePage)
	mux.HandleFunc("POST /{bank}/auth/authorize/decision", s.decide)
	mux.HandleFunc("POST /admin/{bank}/consents/revoke", s.revokeInBankApp)
	mux.HandleFunc("POST /admin/{bank}/faults/investments-unavailable", s.toggleFault)
	return interaction(mux)
}

// MTLSHandler serve o back-channel. Deve rodar num listener TLS com ClientAuth = RequireAndVerifyClientCert.
func (s *Server) MTLSHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /{bank}/auth/par", s.par)
	mux.HandleFunc("POST /{bank}/auth/token", s.token)
	mux.HandleFunc("POST /{bank}/open-banking/consents/v3/consents", s.createConsent)
	mux.HandleFunc("GET /{bank}/open-banking/consents/v3/consents/{id}", s.getConsent)
	mux.HandleFunc("DELETE /{bank}/open-banking/consents/v3/consents/{id}", s.deleteConsent)
	mux.HandleFunc("POST /{bank}/open-banking/consents/v3/consents/{id}/extends", s.extendConsent)
	mux.HandleFunc("GET /{bank}/open-banking/{api}/v1/investments", s.listInvestments)
	mux.HandleFunc("GET /{bank}/open-banking/{api}/v1/investments/{id}", s.investmentDetail)
	mux.HandleFunc("GET /{bank}/open-banking/{api}/v1/investments/{id}/balances", s.investmentBalances)
	return interaction(mux)
}

// SetUnavailable liga/desliga a falha "APIs de investimentos fora do ar" de um banco.
func (s *Server) SetUnavailable(bank string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unavailable[bank] = on
}

// interaction devolve o mesmo x-fapi-interaction-id recebido (ou um novo), como exige o FAPI-BR.
func interaction(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("x-fapi-interaction-id")
		if _, err := uuid.Parse(id); err != nil {
			id = uuid.NewString()
		}
		w.Header().Set("x-fapi-interaction-id", id)
		next.ServeHTTP(w, r)
	})
}

// ---------- erros e envelopes ----------

type ofbError struct {
	status int
	code   string
	detail string
	oauth  bool // erros OAuth ({"error": ...}) nos endpoints do servidor de autorização
}

func (e *ofbError) Error() string { return e.detail }

func fail(status int, code, detail string) *ofbError {
	return &ofbError{status: status, code: code, detail: detail}
}
func oauthErr(status int, code, detail string) *ofbError {
	return &ofbError{status: status, code: code, detail: detail, oauth: true}
}
func invalidClient(d string) *ofbError  { return oauthErr(http.StatusUnauthorized, "invalid_client", d) }
func invalidRequest(d string) *ofbError { return oauthErr(http.StatusBadRequest, "invalid_request", d) }
func invalidGrant(d string) *ofbError   { return oauthErr(http.StatusBadRequest, "invalid_grant", d) }

func (s *Server) writeErr(w http.ResponseWriter, e *ofbError) {
	if e.oauth {
		writeJSON(w, e.status, map[string]string{"error": e.code, "error_description": e.detail})
		return
	}
	writeJSON(w, e.status, map[string]any{
		"errors": []map[string]string{{"code": e.code, "title": e.code, "detail": e.detail}},
		"meta":   map[string]string{"requestDateTime": s.now().Format(time.RFC3339)},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type links struct {
	Self  string `json:"self"`
	First string `json:"first,omitempty"`
	Prev  string `json:"prev,omitempty"`
	Next  string `json:"next,omitempty"`
	Last  string `json:"last,omitempty"`
}

type meta struct {
	RequestDateTime string `json:"requestDateTime"`
	TotalRecords    int    `json:"totalRecords"`
	TotalPages      int    `json:"totalPages"`
}

type envelope struct {
	Data  any   `json:"data"`
	Links links `json:"links"`
	Meta  meta  `json:"meta"`
}

func (s *Server) single(data any, self string) envelope {
	return envelope{data, links{Self: self}, meta{s.now().Format(time.RFC3339), 1, 1}}
}

// paged pagina no estilo OFB (page, page-size), com links absolutos.
func paged[T any](s *Server, items []T, self string, page, size int) (envelope, *ofbError) {
	if page < 1 || size < 1 || size > 1000 {
		return envelope{}, fail(http.StatusUnprocessableEntity, "PARAMETRO_INVALIDO", "Paginação inválida")
	}
	total := max(1, (len(items)+size-1)/size)
	start := min((page-1)*size, len(items))
	end := min(start+size, len(items))
	link := func(p int) string { return fmt.Sprintf("%s?page=%d&page-size=%d", self, p, size) }
	l := links{Self: link(page), First: link(1), Last: link(total)}
	if page > 1 {
		l.Prev = link(page - 1)
	}
	if page < total {
		l.Next = link(page + 1)
	}
	data := items[start:end]
	if data == nil {
		data = []T{}
	}
	return envelope{data, l, meta{s.now().Format(time.RFC3339), len(items), total}}, nil
}

func (s *Server) bank(r *http.Request) (Bank, *ofbError) {
	b, ok := s.banks[r.PathValue("bank")]
	if !ok {
		return b, fail(http.StatusNotFound, "NOT_FOUND", "Instituição "+r.PathValue("bank")+" não existe")
	}
	return b, nil
}

func clientCertificate(r *http.Request) *x509.Certificate {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil
	}
	return r.TLS.PeerCertificates[0]
}

func (s *Server) reject(bank, reason, detail string) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.FAPIRejections.WithLabelValues(bank, reason).Inc()
	}
	s.cfg.Log.Warn("requisição recusada por segurança", "bank", bank, "reason", reason, "detail", detail)
}

// nameUUID reproduz o UUID.nameUUIDFromBytes do Java (MD5, versão 3, sem namespace), para que os ids
// de investimento sejam os mesmos do mock Kotlin.
func nameUUID(seed string) string {
	sum := md5.Sum([]byte(seed))
	sum[6] = sum[6]&0x0f | 0x30
	sum[8] = sum[8]&0x3f | 0x80
	return uuid.UUID(sum).String()
}
