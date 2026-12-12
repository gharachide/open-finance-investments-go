// Package httpapi é o adaptador HTTP da API pública (net/http da biblioteca padrão, sem framework).
package httpapi

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/shopspring/decimal"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/ofb"
	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
	"github.com/gharachide/open-finance-investments-go/internal/observability"
	"github.com/gharachide/open-finance-investments-go/internal/security"
)

func init() {
	// Valores monetários saem como número JSON (como o BigDecimal no Jackson), não como string.
	decimal.MarshalJSONWithoutQuotes = true
}

// UserHeader identifica o usuário final. Para manter o projeto focado em Open Finance, o CPF chega neste header;
// em produção ele viria do token OIDC da sessão do app.
const UserHeader = "X-User-Cpf"

//go:embed openapi.yaml
var openAPI []byte

type Deps struct {
	Consents    *app.ConsentContext
	Portfolio   *app.Portfolio
	Signing     *security.SigningKey
	Metrics     *observability.Metrics
	Log         *slog.Logger
	Ready       func(ctx context.Context) error // ping do banco
	JobsToken   string                          // protege POST /internal/jobs/sync
	MetricsUser string                          // basic auth opcional no /metrics (para scrape externo)
	MetricsPass string
	SyncBatch   int
}

// New monta o roteador. extra recebe rotas adicionais (ex.: o banco simulado embutido em /mock/).
func New(d Deps, extra func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	h := &handlers{d}
	route := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, h.instrument(pattern, fn))
	}
	route("GET /api/v1/institutions", h.institutions)
	route("POST /api/v1/consents", h.createConsent)
	route("GET /api/v1/consents", h.listConsents)
	route("GET /api/v1/consents/callback", h.callback)
	route("GET /api/v1/consents/{id}", h.getConsent)
	route("GET /api/v1/consents/{id}/history", h.history)
	route("POST /api/v1/consents/{id}/extends", h.extend)
	route("DELETE /api/v1/consents/{id}", h.revoke)
	route("GET /api/v1/investments/portfolio", h.portfolio)
	route("POST /internal/jobs/sync", h.syncJob)
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, d.Signing.PublicJWKS()) })
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openAPI)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "UP"}) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if d.Ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := d.Ready(ctx); err != nil {
				writeJSON(w, 503, map[string]string{"status": "DOWN", "error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, map[string]string{"status": "UP"})
	})
	mux.Handle("GET /metrics", h.metricsAuth(promhttp.HandlerFor(d.Metrics.Registry, promhttp.HandlerOpts{
		// OpenMetrics (quando o scraper pede) carrega os exemplars com trace_id
		EnableOpenMetrics: true,
	})))
	if extra != nil {
		extra(mux)
	}
	return interaction(recoverer(d.Log, mux))
}

type handlers struct{ Deps }

// ---------- middleware ----------

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }

// instrument mede, rastreia e converte erros em Problem Details (RFC 9457).
func (h *handlers) instrument(route string, fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("http").Start(ctx, route)
		defer span.End()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		if err := fn(sw, r.WithContext(ctx)); err != nil {
			h.problem(sw, r.WithContext(ctx), err)
		}
		method, path, _ := strings.Cut(route, " ")
		h.Metrics.ObserveHTTP(ctx, method, path, sw.status, time.Since(start)) // span ainda aberto (End no defer)
	})
}

// interaction aceita (ou gera) um x-fapi-interaction-id, devolve na resposta e coloca no contexto dos logs.
func interaction(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(ofb.InteractionHeader)
		if _, err := uuid.Parse(id); err != nil {
			id = uuid.NewString()
		}
		w.Header().Set(ofb.InteractionHeader, id)
		next.ServeHTTP(w, r.WithContext(observability.WithInteractionID(r.Context(), id)))
	})
}

func recoverer(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler {
				log.ErrorContext(r.Context(), "pânico no handler", "panic", v, "path", r.URL.Path)
				writeProblem(w, 500, "INTERNAL_ERROR", "Erro interno", nil)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (h *handlers) metricsAuth(next http.Handler) http.Handler {
	if h.MetricsUser == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(h.MetricsUser)) != 1 || subtle.ConstantTimeCompare([]byte(p), []byte(h.MetricsPass)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------- erros ----------

const errorsDoc = "https://github.com/gharachide/open-finance-investments-go/blob/main/docs/errors.md"

func writeProblem(w http.ResponseWriter, status int, code, detail string, extra map[string]any) {
	body := map[string]any{
		"type": errorsDoc + "#" + strings.ToLower(strings.ReplaceAll(code, "_", "-")), "title": http.StatusText(status),
		"status": status, "detail": detail, "code": code,
	}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

var kindStatus = map[shared.Kind]int{
	shared.KindNotFound: 404, shared.KindInvalidConsentState: 409, shared.KindConsentNotActive: 403,
	shared.KindInvalidAuthorization: 400, shared.KindInvalidRequest: 422,
}

type badRequest struct{ msg string }

func (b badRequest) Error() string { return b.msg }

func (h *handlers) problem(w http.ResponseWriter, r *http.Request, err error) {
	var te *ofb.TransmitterError
	var br badRequest
	switch {
	case shared.KindOf(err) != "":
		writeProblem(w, kindStatus[shared.KindOf(err)], string(shared.KindOf(err)), err.Error(), nil)
	case errors.As(err, &br):
		writeProblem(w, 400, "BAD_REQUEST", br.msg, nil)
	case errors.As(err, &te):
		h.Log.WarnContext(r.Context(), "falha na transmissora", "institution", te.Institution, "error", te.Msg)
		status := 502
		if te.Status == 0 || te.Status >= 500 {
			status = 503
		}
		extra := map[string]any{"institutionId": string(te.Institution)}
		if te.Code != "" {
			extra["transmitterErrorCode"] = te.Code
		}
		writeProblem(w, status, "TRANSMITTER_ERROR", "A instituição "+string(te.Institution)+" não respondeu como esperado", extra)
	default:
		h.Log.ErrorContext(r.Context(), "erro inesperado", "error", err, "path", r.URL.Path)
		writeProblem(w, 500, "INTERNAL_ERROR", "Erro interno", nil)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func user(r *http.Request) (shared.CPF, error) {
	raw := r.Header.Get(UserHeader)
	if raw == "" {
		return shared.CPF{}, badRequest{"Header " + UserHeader + " ausente"}
	}
	cpf, err := shared.ParseCPF(raw)
	if err != nil {
		return cpf, badRequest{"CPF inválido"}
	}
	return cpf, nil
}

func consentID(r *http.Request) (shared.ConsentID, error) {
	id, err := shared.ParseConsentID(r.PathValue("id"))
	if err != nil {
		return id, badRequest{err.Error()}
	}
	return id, nil
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return badRequest{"JSON inválido: " + err.Error()}
	}
	return nil
}

// ---------- handlers ----------

func (h *handlers) institutions(w http.ResponseWriter, _ *http.Request) error {
	out := []institutionResponse{}
	for _, i := range h.Consents.Directory.All() {
		out = append(out, institutionResponse{string(i.ID), i.Name, i.CNPJ})
	}
	writeJSON(w, 200, out)
	return nil
}

func (h *handlers) createConsent(w http.ResponseWriter, r *http.Request) error {
	owner, err := user(r)
	if err != nil {
		return err
	}
	var body createConsentRequest
	if err := decode(r, &body); err != nil {
		return err
	}
	if len(body.DataGroups) == 0 {
		return badRequest{"dataGroups: não pode ser vazio"}
	}
	var groups []consent.DataGroup
	for _, g := range body.DataGroups {
		dg, ok := consent.ParseDataGroup(g)
		if !ok {
			return badRequest{"dataGroups: valor inválido " + g}
		}
		groups = append(groups, dg)
	}
	inst, err := shared.ParseInstitutionID(body.InstitutionID)
	if err != nil {
		return badRequest{err.Error()}
	}
	expiresAt := h.Consents.Now().Add(90 * 24 * time.Hour)
	if body.ExpirationDateTime != nil {
		expiresAt = body.ExpirationDateTime.UTC()
	}
	res, err := h.Consents.RequestConsent(r.Context(), app.RequestConsentCommand{Owner: owner, InstitutionID: inst, DataGroups: groups, ExpiresAt: expiresAt})
	if err != nil {
		return err
	}
	writeJSON(w, 201, consentCreatedResponse{consentOf(res.Consent), res.AuthorizationURL.String()})
	return nil
}

func (h *handlers) listConsents(w http.ResponseWriter, r *http.Request) error {
	owner, err := user(r)
	if err != nil {
		return err
	}
	list, err := h.Consents.ListConsents(r.Context(), owner)
	if err != nil {
		return err
	}
	out := make([]consentResponse, 0, len(list))
	for _, c := range list {
		out = append(out, consentOf(c))
	}
	writeJSON(w, 200, out)
	return nil
}

func (h *handlers) owned(r *http.Request) (consent.Consent, error) {
	owner, err := user(r)
	if err != nil {
		return consent.Consent{}, err
	}
	id, err := consentID(r)
	if err != nil {
		return consent.Consent{}, err
	}
	return h.Consents.GetConsent(r.Context(), owner, id)
}

func (h *handlers) getConsent(w http.ResponseWriter, r *http.Request) error {
	c, err := h.owned(r)
	if err != nil {
		return err
	}
	writeJSON(w, 200, consentOf(c))
	return nil
}

func (h *handlers) history(w http.ResponseWriter, r *http.Request) error {
	c, err := h.owned(r)
	if err != nil {
		return err
	}
	out := make([]transitionResponse, len(c.History))
	for i, t := range c.History {
		out[i] = transitionOf(t)
	}
	writeJSON(w, 200, out)
	return nil
}

func (h *handlers) extend(w http.ResponseWriter, r *http.Request) error {
	owner, err := user(r)
	if err != nil {
		return err
	}
	id, err := consentID(r)
	if err != nil {
		return err
	}
	var body extendConsentRequest
	if err := decode(r, &body); err != nil {
		return err
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" { // atrás do proxy do PaaS
		ip = strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	ua := r.Header.Get("User-Agent")
	if ua == "" {
		ua = "desconhecido"
	}
	c, err := h.Consents.ExtendConsent(r.Context(), owner, id, body.ExpirationDateTime.UTC(), app.CustomerContext{IPAddress: ip, UserAgent: ua})
	if err != nil {
		return err
	}
	writeJSON(w, 200, consentOf(c))
	return nil
}

func (h *handlers) revoke(w http.ResponseWriter, r *http.Request) error {
	owner, err := user(r)
	if err != nil {
		return err
	}
	id, err := consentID(r)
	if err != nil {
		return err
	}
	c, err := h.Consents.RevokeConsent(r.Context(), owner, id)
	if err != nil {
		return err
	}
	writeJSON(w, 200, consentOf(c))
	return nil
}

var resultPage = template.Must(template.New("r").Parse(`<!DOCTYPE html><html lang="pt-BR"><head><meta charset="utf-8"><title>OFCI · {{.Title}}</title>
<style>body{font-family:system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;margin:0;background:#0f1a17;color:#e8f2ee}
main{max-width:440px;padding:32px;border-radius:16px;background:#16241f}code{color:#7ee2b8}</style></head>
<body><main><h1>{{.Title}}</h1><p>{{.Text}}</p><p>Consentimento <code>{{.ID}}</code></p></main></body></html>`))

// callback é o redirect_uri: acessado pelo navegador do usuário, por isso responde HTML.
func (h *handlers) callback(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if q.Get("state") == "" {
		return badRequest{"state ausente"}
	}
	c, err := h.Consents.CompleteAuthorization(r.Context(), app.CompleteAuthorizationCommand{
		State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error"), Issuer: q.Get("iss"),
	})
	if err != nil {
		return err
	}
	title, text := "Consentimento autorizado", "O OFCI já pode acessar os dados de "+string(c.InstitutionID)+" até "+c.ExpiresAt.Format(time.DateOnly)+"."
	if c.Status != consent.Authorised {
		reason := ""
		if c.Rejection != nil {
			reason = string(c.Rejection.Reason)
		}
		title, text = "Consentimento não autorizado", "Nenhum dado de "+string(c.InstitutionID)+" será compartilhado ("+reason+")."
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return resultPage.Execute(w, map[string]string{"Title": title, "Text": text, "ID": c.ID.String()})
}

func (h *handlers) portfolio(w http.ResponseWriter, r *http.Request) error {
	owner, err := user(r)
	if err != nil {
		return err
	}
	var profile *investment.Profile
	if raw := r.URL.Query().Get("profile"); raw != "" {
		p, ok := investment.ParseProfile(strings.ToUpper(raw))
		if !ok {
			return badRequest{"profile deve ser CONSERVADOR, MODERADO ou ARROJADO"}
		}
		profile = &p
	}
	res, err := h.Portfolio.Consolidate(r.Context(), owner)
	if err != nil {
		return err
	}
	writeJSON(w, 200, portfolioOf(res, profile))
	return nil
}

// syncJob roda o job de ciclo de vida sob demanda. Pensado para um cron externo (GitHub Actions, cron-job.org)
// em vez de um ticker interno: assim o Postgres serverless pode escalar a zero entre execuções.
func (h *handlers) syncJob(w http.ResponseWriter, r *http.Request) error {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if h.JobsToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(h.JobsToken)) != 1 {
		writeProblem(w, 401, "UNAUTHORIZED", "Token do job inválido", nil)
		return nil
	}
	res, err := h.Consents.SyncConsents(r.Context(), max(h.SyncBatch, 1))
	if err != nil {
		return err
	}
	h.Metrics.SyncFailures.Add(float64(res.Failed))
	writeJSON(w, 200, res)
	return nil
}

func sortByGrossDesc(ps []investment.Position) {
	slices.SortStableFunc(ps, func(a, b investment.Position) int { return -a.Gross.Cmp(b.Gross) })
}
