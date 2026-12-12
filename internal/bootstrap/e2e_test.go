package bootstrap_test

// Testes ponta a ponta: o binário inteiro em processo (API + banco simulado embutido com mTLS de verdade num
// listener local), percorrendo os mesmos cenários dos testes ponta a ponta do projeto Kotlin.
// Com OFCI_TEST_DATABASE_URL definida, os mesmos testes rodam sobre Postgres em vez da memória.

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/ofb"
	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/bootstrap"
	"github.com/gharachide/open-finance-investments-go/internal/config"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
	"github.com/gharachide/open-finance-investments-go/internal/pki"
)

var (
	spans    *tracetest.SpanRecorder
	env      *bootstrap.App
	contract *contractChecker
	api      string
	mtls     string
	offset   atomic.Int64 // deslocamento do relógio (ns), para simular a passagem do tempo
)

const jobsToken = "segredo-do-cron"

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, _ := os.MkdirTemp("", "ofci-e2e")
	defer os.RemoveAll(dir)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	mln, _ := net.Listen("tcp", "127.0.0.1:0")
	api = "http://" + ln.Addr().String()
	mtls = "https://localhost:" + strings.Split(mln.Addr().String(), ":")[1]
	cfg, err := config.FromEnv(func(k string) string {
		return map[string]string{
			"OFCI_HTTP_ADDR": ln.Addr().String(), "OFCI_PUBLIC_URL": api, "PKI_DIR": dir,
			"OFCI_SYNC_INTERVAL": "0", "OFCI_JOBS_TOKEN": jobsToken,
			"DATABASE_URL": os.Getenv("OFCI_TEST_DATABASE_URL"), "OFCI_DB_GAUGES": "true",
		}[k]
	})
	if err != nil {
		panic(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("OFCI_TEST_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	// Tracing como em produção com OTLP ligado, mas gravando em memória: os exemplars precisam de spans gravados.
	spans = tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(spans)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env, err = bootstrap.Build(ctx, cfg, log, bootstrap.Options{
		HTTPListener: ln, MockMTLSListener: mln,
		Clock: func() time.Time { return time.Now().Add(time.Duration(offset.Load())) },
	})
	if err != nil {
		panic(err)
	}
	srv := &http.Server{Handler: env.Handler}
	go srv.Serve(ln)
	env.Start(ctx)
	if err := env.Directory.Refresh(ctx); err != nil {
		panic(err)
	}
	if contract, err = loadContract(api); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	noRedirect.Transport = contract
	code := m.Run()
	if v := contract.drain(); len(v) > 0 {
		fmt.Fprintln(os.Stderr, "violações do contrato fora de testes:\n  "+strings.Join(v, "\n  "))
		code = 1
	}
	if u := contract.uncovered(); len(u) > 0 && code == 0 && !testing.Short() && flagRunAll() {
		fmt.Fprintln(os.Stderr, "operações do openapi.yaml que nenhum teste exercitou:\n  "+strings.Join(u, "\n  "))
		code = 1
	}
	if code == 0 && flagRunAll() {
		problems, err := checkObservability(api, os.Getenv("OFCI_TEST_DATABASE_URL") != "")
		if err != nil || len(problems) > 0 {
			fmt.Fprintln(os.Stderr, "dashboard/alertas divergem do /metrics:", err, "\n  "+strings.Join(problems, "\n  "))
			code = 1
		}
	}
	cancel()
	_ = srv.Close()
	env.Close(context.Background())
	return code
}

// ---------- helpers ----------

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func newUser() string {
	// CPF válido aleatório
	for {
		d := make([]int, 11)
		for i := 0; i < 9; i++ {
			d[i] = int(uuid.New()[i]) % 10
		}
		for j := 9; j < 11; j++ {
			sum := 0
			for i := 0; i < j; i++ {
				sum += d[i] * (j + 1 - i)
			}
			d[j] = (sum * 10 % 11) % 10
		}
		s := ""
		for _, x := range d {
			s += fmt.Sprint(x)
		}
		if _, err := shared.ParseCPF(s); err == nil {
			return s
		}
	}
}

type resp struct {
	Status int
	Body   string
	Header http.Header
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.Body), &m); err != nil {
		t.Fatalf("JSON inválido (%d): %s", r.Status, r.Body)
	}
	return m
}

func (r resp) list(t *testing.T) []any {
	t.Helper()
	var l []any
	if err := json.Unmarshal([]byte(r.Body), &l); err != nil {
		t.Fatalf("JSON inválido (%d): %s", r.Status, r.Body)
	}
	return l
}

func call(t *testing.T, method, u, user, contentType, body string, expect int) resp {
	t.Helper()
	req, _ := http.NewRequest(method, u, strings.NewReader(body))
	if user != "" {
		req.Header.Set("X-User-Cpf", user)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	for _, v := range contract.drain() {
		t.Errorf("contrato: %s", v)
	}
	if expect != 0 && res.StatusCode != expect {
		t.Fatalf("esperava %d, veio %d em %s %s: %s", expect, res.StatusCode, method, u, b)
	}
	return resp{res.StatusCode, string(b), res.Header}
}

func get(t *testing.T, u, user string) map[string]any {
	t.Helper()
	return call(t, "GET", u, user, "", "", 200).json(t)
}

// connect cria o consentimento no OFCI, "clica" na tela do banco e segue o callback. Devolve o id e o callback.
func connect(t *testing.T, bank, user, groups, decision string) (string, string) {
	t.Helper()
	created := call(t, "POST", api+"/api/v1/consents", user, "application/json",
		fmt.Sprintf(`{"institutionId":%q,"dataGroups":[%s]}`, bank, groups), 201).json(t)
	authURL, _ := url.Parse(created["authorizationUrl"].(string))
	if !strings.Contains(authURL.RawQuery, "request_uri=") {
		t.Fatalf("sem request_uri (PAR): %s", authURL)
	}
	page := call(t, "GET", authURL.String(), "", "", "", 200).Body
	if !strings.Contains(page, "Autorizar") {
		t.Fatalf("tela de autorização inesperada: %s", page)
	}
	decisionURL := strings.TrimSuffix(authURL.String(), "?"+authURL.RawQuery) + "/decision"
	r := call(t, "POST", decisionURL, "", "application/x-www-form-urlencoded", authURL.RawQuery+"&decision="+decision, 302)
	callback := r.Header.Get("Location")
	if !strings.Contains(callback, "iss=") {
		t.Fatalf("callback sem iss (RFC 9207): %s", callback)
	}
	call(t, "GET", callback, "", "", "", 0)
	return created["consent"].(map[string]any)["id"].(string), callback
}

func events(t *testing.T, id, user string) []string {
	t.Helper()
	var out []string
	for _, e := range call(t, "GET", api+"/api/v1/consents/"+id+"/history", user, "", "", 200).list(t) {
		out = append(out, e.(map[string]any)["event"].(string))
	}
	return out
}

func externalID(t *testing.T, id, user string) string {
	return get(t, api+"/api/v1/consents/"+id, user)["transmitterConsentId"].(string)
}

func revokeInBankApp(t *testing.T, bank, external string) {
	call(t, "POST", api+"/mock/admin/"+bank+"/consents/revoke?consentId="+external, "", "", "", 200)
}

func fault(t *testing.T, bank string, on bool) {
	call(t, "POST", fmt.Sprintf("%s/mock/admin/%s/faults/investments-unavailable?enabled=%t", api, bank, on), "", "", "", 200)
}

func portfolio(t *testing.T, user, query string) map[string]any {
	return get(t, api+"/api/v1/investments/portfolio"+query, user)
}

func items(m map[string]any, k string) []map[string]any {
	var out []map[string]any
	for _, x := range m[k].([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func eq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: veio %v, esperava %v", what, got, want)
	}
}

func eqSlice(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: veio %v, esperava %v", what, got, want)
	}
}

// ---------- consentimentos ----------

func TestDiscoversInstitutionsInTheDirectory(t *testing.T) {
	var ids []string
	for _, i := range call(t, "GET", api+"/api/v1/institutions", "", "", "", 200).list(t) {
		ids = append(ids, i.(map[string]any)["id"].(string))
	}
	eqSlice(t, "instituições", ids, []string{"banco-a", "banco-b"})
}

func TestAuthorise(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	c := get(t, api+"/api/v1/consents/"+id, user)
	eq(t, "status", c["status"], any("AUTHORISED"))
	eq(t, "lastEvent", c["lastEvent"], any("AUTHORISED"))
	eqSlice(t, "eventos", events(t, id, user), []string{"REQUESTED", "AUTHORISED"})

	// o access token guardado está vinculado ao certificado do OFCI (RFC 8705)
	ts, err := env.Consents.Vault.Find(context.Background(), shared.ConsentID(uuid.MustParse(id)))
	if err != nil || ts == nil {
		t.Fatal("token não guardado", err)
	}
	parts := strings.Split(ts.AccessToken, ".")
	payload, _ := base64URL(parts[1])
	var claims struct {
		Cnf map[string]string `json:"cnf"`
	}
	_ = json.Unmarshal(payload, &claims)
	cert, _ := pki.LoadKeyPair(env.PKI.ClientCert(), env.PKI.ClientKey())
	eq(t, "cnf.x5t#S256", claims.Cnf["x5t#S256"], pki.Thumbprint(cert.Leaf))
}

func TestUserRejectsAtTheBank(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-b", user, `"INVESTIMENTOS"`, "reject")
	c := get(t, api+"/api/v1/consents/"+id, user)
	eq(t, "status", c["status"], any("REJECTED"))
	rej := c["rejection"].(map[string]any)
	eq(t, "reason", rej["reason"], any("CUSTOMER_MANUALLY_REJECTED"))
	eq(t, "rejectedBy", rej["rejectedBy"], any("USER"))
	eqSlice(t, "eventos", events(t, id, user), []string{"REQUESTED", "REJECTED_BY_USER"})
}

func TestAuthorisationWindowExpires(t *testing.T) {
	user := newUser()
	created := call(t, "POST", api+"/api/v1/consents", user, "application/json", `{"institutionId":"banco-a","dataGroups":["INVESTIMENTOS"]}`, 201).json(t)
	id := created["consent"].(map[string]any)["id"].(string)
	offset.Store(int64(61 * time.Minute))
	defer offset.Store(0)
	c := get(t, api+"/api/v1/consents/"+id, user)
	eq(t, "status", c["status"], any("REJECTED"))
	eq(t, "lastEvent", c["lastEvent"], any("AUTHORISATION_EXPIRED"))
	rej := c["rejection"].(map[string]any)
	eq(t, "reason", rej["reason"], any("CONSENT_EXPIRED"))
	eq(t, "rejectedBy", rej["rejectedBy"], any("ASPSP"))
}

func TestExtend(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	before, _ := time.Parse(time.RFC3339, get(t, api+"/api/v1/consents/"+id, user)["expiresAt"].(string))
	newExp := before.Add(60 * 24 * time.Hour).Truncate(time.Second).UTC()
	c := call(t, "POST", api+"/api/v1/consents/"+id+"/extends", user, "application/json",
		fmt.Sprintf(`{"expirationDateTime":%q}`, newExp.Format(time.RFC3339)), 200).json(t)
	eq(t, "status", c["status"], any("AUTHORISED"))
	eq(t, "extensions", c["extensions"], any(float64(1)))
	got, _ := time.Parse(time.RFC3339, c["expiresAt"].(string))
	eq(t, "expiresAt", got.Equal(newExp), true)
	eqSlice(t, "eventos", events(t, id, user), []string{"REQUESTED", "AUTHORISED", "EXTENDED"})
}

func TestRevokeThroughOFCI(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-b", user, `"INVESTIMENTOS"`, "approve")
	c := call(t, "DELETE", api+"/api/v1/consents/"+id, user, "", "", 200).json(t)
	eq(t, "status", c["status"], any("REJECTED"))
	eq(t, "lastEvent", c["lastEvent"], any("REVOKED_BY_USER"))
	eq(t, "reason", c["rejection"].(map[string]any)["reason"], any("CUSTOMER_MANUALLY_REVOKED"))
	ts, _ := env.Consents.Vault.Find(context.Background(), shared.ConsentID(uuid.MustParse(id)))
	if ts != nil {
		t.Fatal("tokens deveriam ter sido apagados do cofre")
	}
}

func TestSyncJobDetectsRevocationInTheBankApp(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	revokeInBankApp(t, "banco-a", externalID(t, id, user))

	// sem o token do cron: 401
	call(t, "POST", api+"/internal/jobs/sync", "", "", "", 401)
	req, _ := http.NewRequest("POST", api+"/internal/jobs/sync", nil)
	req.Header.Set("Authorization", "Bearer "+jobsToken)
	res, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Checked, Changed, Failed int }
	_ = json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	eq(t, "HTTP", res.StatusCode, 200)
	if out.Changed < 1 {
		t.Fatalf("job não detectou a revogação: %+v", out)
	}
	c := get(t, api+"/api/v1/consents/"+id, user)
	eq(t, "status", c["status"], any("REJECTED"))
	eq(t, "lastEvent", c["lastEvent"], any("REVOKED_AT_TRANSMITTER"))
	rej := c["rejection"].(map[string]any)
	eq(t, "reason", rej["reason"], any("CUSTOMER_MANUALLY_REVOKED"))
	eq(t, "rejectedBy", rej["rejectedBy"], any("USER"))
}

func TestCallbackCannotBeReplayed(t *testing.T) {
	user := newUser()
	_, callback := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	r := call(t, "GET", callback, "", "", "", 0)
	if r.Status < 400 {
		t.Fatalf("callback repetido deveria falhar, veio %d: %s", r.Status, r.Body)
	}
}

func TestCallbackRejectsMixUp(t *testing.T) {
	user := newUser()
	created := call(t, "POST", api+"/api/v1/consents", user, "application/json", `{"institutionId":"banco-a","dataGroups":["INVESTIMENTOS"]}`, 201).json(t)
	authURL, _ := url.Parse(created["authorizationUrl"].(string))
	decisionURL := strings.TrimSuffix(authURL.String(), "?"+authURL.RawQuery) + "/decision"
	cb, _ := url.Parse(call(t, "POST", decisionURL, "", "application/x-www-form-urlencoded", authURL.RawQuery+"&decision=approve", 302).Header.Get("Location"))
	q := cb.Query()
	q.Set("iss", strings.Replace(q.Get("iss"), "banco-a", "banco-b", 1)) // resposta "vinda" de outro emissor
	cb.RawQuery = q.Encode()
	r := call(t, "GET", cb.String(), "", "", "", 0)
	if r.Status < 400 {
		t.Fatalf("mix-up deveria falhar, veio %d: %s", r.Status, r.Body)
	}
	id := created["consent"].(map[string]any)["id"].(string)
	if get(t, api+"/api/v1/consents/"+id, user)["status"] == "AUTHORISED" {
		t.Fatal("consentimento não pode ser autorizado com iss de outro banco")
	}
}

func TestUserIsolation(t *testing.T) {
	user, other := newUser(), newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	eq(t, "lista do outro", len(call(t, "GET", api+"/api/v1/consents", other, "", "", 200).list(t)), 0)
	call(t, "GET", api+"/api/v1/consents/"+id, other, "", "", 404)
	call(t, "DELETE", api+"/api/v1/consents/"+id, other, "", "", 404)
	eq(t, "carteira do outro", len(portfolio(t, other, "")["positions"].([]any)), 0)
}

func TestRequiresValidCPF(t *testing.T) {
	call(t, "GET", api+"/api/v1/consents", "", "", "", 400)
	call(t, "GET", api+"/api/v1/consents", "12345678900", "", "", 400)
}

// ---------- segurança do back-channel (mTLS) ----------

func mtlsClient(t *testing.T, certFile, keyFile string) *http.Client {
	roots, err := pki.LoadCertPool(env.PKI.CACert())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if certFile != "" {
		c, err := pki.LoadKeyPair(certFile, keyFile)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Certificates = []tls.Certificate{c}
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

func TestStolenTokenWithAnotherCompanyCertificateGets401(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	ts, _ := env.Consents.Vault.Find(context.Background(), shared.ConsentID(uuid.MustParse(id)))

	req, _ := http.NewRequest("GET", mtls+"/banco-a/open-banking/bank-fixed-incomes/v1/investments", nil)
	req.Header.Set("Authorization", "Bearer "+ts.AccessToken)
	req.Header.Set("x-fapi-interaction-id", uuid.NewString())
	res, err := mtlsClient(t, env.PKI.IntruderCert(), env.PKI.IntruderKey()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	eq(t, "HTTP", res.StatusCode, 401)
	if !strings.Contains(string(b), "RFC 8705") {
		t.Fatalf("corpo: %s", b)
	}
	// o dono legítimo continua lendo normalmente
	eq(t, "posições", len(portfolio(t, user, "")["positions"].([]any)), 5)
}

func TestNoClientCertificateFailsTheHandshake(t *testing.T) {
	_, err := mtlsClient(t, "", "").Get(mtls + "/banco-a/open-banking/consents/v3/consents/x")
	if err == nil {
		t.Fatal("handshake deveria falhar sem certificado de cliente")
	}
}

func TestBackChannelIsNotExposedOnThePublicPort(t *testing.T) {
	r := call(t, "POST", api+"/mock/banco-a/auth/token", "", "application/x-www-form-urlencoded", "grant_type=client_credentials", 0)
	if r.Status < 400 {
		t.Fatalf("token endpoint não pode responder fora do mTLS: %d", r.Status)
	}
}

// ---------- investimentos ----------

func TestPortfolioTwoBanks(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	connect(t, "banco-b", user, `"INVESTIMENTOS"`, "approve")
	p := portfolio(t, user, "?profile=MODERADO")

	eq(t, "complete", p["complete"], any(true))
	var statuses []string
	for _, s := range items(p, "sources") {
		statuses = append(statuses, s["status"].(string))
	}
	eqSlice(t, "sources", statuses, []string{"OK", "OK"})
	eq(t, "posições", len(p["positions"].([]any)), 12)
	keys := map[string]bool{}
	sum := 0.0
	for _, b := range items(p, "byProduct") {
		keys[b["key"].(string)] = true
		sum += b["share"].(float64)
	}
	for _, k := range []string{"RENDA_FIXA_BANCARIA", "RENDA_FIXA_CREDITO", "TESOURO_DIRETO", "FUNDOS", "RENDA_VARIAVEL"} {
		if !keys[k] {
			t.Errorf("byProduct sem %s", k)
		}
	}
	if sum < 0.9998 || sum > 1.0002 {
		t.Errorf("participações somam %v", sum)
	}

	var fgc map[string]any
	kinds := map[string]bool{}
	for _, a := range items(p, "alerts") {
		kinds[a["kind"].(string)] = true
		if a["kind"] == "FGC_LIMIT_EXCEEDED" {
			fgc = a
		}
	}
	if fgc == nil {
		t.Fatal("sem alerta de FGC")
	}
	eq(t, "emissor", fgc["issuer"], any("Banco C S.A."))
	if !strings.Contains(fgc["message"].(string), "somando banco-a e banco-b") {
		t.Errorf("mensagem do FGC: %s", fgc["message"])
	}
	if !kinds["ISSUER_CONCENTRATION"] {
		t.Error("sem alerta de concentração")
	}

	var lci, cdb map[string]any
	for _, pos := range items(p, "positions") {
		switch pos["investmentType"] {
		case "LCI":
			lci = pos
		case "CDB":
			if cdb == nil {
				cdb = pos
			}
		}
	}
	eq(t, "IR da LCI", lci["taxes"], any(float64(0)))
	if cdb["taxes"].(float64) <= 0 {
		t.Error("CDB deveria pagar IR")
	}
	if !strings.Contains(cdb["rate"].(string), "do CDI") {
		t.Errorf("taxa do CDB: %s", cdb["rate"])
	}
	reb := p["rebalancing"].(map[string]any)
	if len(reb["moves"].([]any)) == 0 {
		t.Error("rebalanceamento sem movimentos")
	}
	eq(t, "ajustes de FGC", len(reb["fgcAdjustments"].([]any)), 1)

	metrics := call(t, "GET", api+"/metrics", "", "", "", 200).Body
	for _, re := range []string{
		`ofci_investments_consolidations_total\{[^}]*outcome="complete"`,
		`ofci_transmitter_calls_seconds_count\{[^}]*api="bank-fixed-incomes:balances"`,
		`ofci_consent_transitions_total\{[^}]*event="AUTHORISED"`,
		`ofci_consent_time_to_authorise_seconds_count\{[^}]*institution="banco-a"`,
		`ofci_directory_institutions 2`,
	} {
		if !regexp.MustCompile(re).MatchString(metrics) {
			t.Errorf("métrica ausente: %s", re)
		}
	}
}

func TestPortfolioWithBankDownIsPartial(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	connect(t, "banco-b", user, `"INVESTIMENTOS"`, "approve")
	fault(t, "banco-b", true)
	func() {
		defer fault(t, "banco-b", false)
		p := portfolio(t, user, "")
		eq(t, "complete", p["complete"], any(false))
		st := map[string]string{}
		for _, s := range items(p, "sources") {
			st[s["institutionId"].(string)] = s["status"].(string)
		}
		eq(t, "banco-a", st["banco-a"], "OK")
		eq(t, "banco-b", st["banco-b"], "UNAVAILABLE")
		eq(t, "posições", len(p["positions"].([]any)), 5)
		for _, a := range items(p, "alerts") {
			if a["kind"] == "FGC_LIMIT_EXCEEDED" {
				t.Error("o risco do FGC só aparece com os dois bancos")
			}
		}
	}()
	eq(t, "complete depois", portfolio(t, user, "")["complete"], any(true))
}

func TestPortfolioDropsInstitutionRevokedInTheBankApp(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	bankB, _ := connect(t, "banco-b", user, `"INVESTIMENTOS"`, "approve")
	revokeInBankApp(t, "banco-b", externalID(t, bankB, user))

	p := portfolio(t, user, "")
	for _, s := range items(p, "sources") {
		if s["institutionId"] == "banco-b" {
			eq(t, "status banco-b", s["status"], any("CONSENT_ENDED"))
		}
	}
	eq(t, "consentimento", get(t, api+"/api/v1/consents/"+bankB, user)["status"], any("REJECTED"))
	var ids []string
	for _, s := range items(portfolio(t, user, ""), "sources") {
		ids = append(ids, s["institutionId"].(string))
	}
	eqSlice(t, "fontes", ids, []string{"banco-a"})
}

func TestAccountsOnlyConsentIsNotInThePortfolio(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"CONTAS"`, "approve")
	p := portfolio(t, user, "")
	eq(t, "fontes", len(p["sources"].([]any)), 0)
	eq(t, "posições", len(p["positions"].([]any)), 0)
}

func TestMockRejectionsAreCounted(t *testing.T) {
	TestStolenTokenWithAnotherCompanyCertificateGets401(t)
	metrics := call(t, "GET", api+"/metrics", "", "", "", 200).Body
	if !regexp.MustCompile(`mock_fapi_rejections_total\{[^}]*reason="token_cnf_mismatch"`).MatchString(metrics) {
		t.Error("rejeição do mock não contada")
	}
}

func TestHealthAndDocs(t *testing.T) {
	call(t, "GET", api+"/healthz", "", "", "", 200)
	call(t, "GET", api+"/readyz", "", "", "", 200)
	if !strings.Contains(call(t, "GET", api+"/openapi.yaml", "", "", "", 200).Body, "openapi:") {
		t.Error("openapi.yaml vazio")
	}
	jwks := call(t, "GET", api+"/.well-known/jwks.json", "", "", "", 200).json(t)
	eq(t, "chaves", len(jwks["keys"].([]any)), 1)
}

func base64URL(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// Várias réplicas encontram o token expirado ao mesmo tempo. O refresh_token é rotativo: sem um lock
// compartilhado, a segunda renovação recebe invalid_grant e o consentimento seria dado como encerrado.
// Com Postgres, o lock é pg_advisory_xact_lock (cada "réplica" usa outra conexão).
func TestConcurrentRefreshAcrossReplicas(t *testing.T) {
	user := newUser()
	id, _ := connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	ctx := context.Background()
	cid := shared.ConsentID(uuid.MustParse(id))
	before, _ := env.Consents.Vault.Find(ctx, cid)
	c, err := env.Consents.Consents.FindByID(ctx, cid)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	inst, _ := env.Directory.Find("banco-a")

	refreshes := func(outcome string) float64 {
		return testutil.ToFloat64(env.Metrics.TokenRefreshes.WithLabelValues("banco-a", outcome))
	}
	renewed0, reused0 := refreshes("renewed"), refreshes("reused")
	offset.Store(int64(16 * time.Minute)) // access token do mock vale 15 min
	defer offset.Store(0)

	const replicas = 6
	tokens := make([]string, replicas)
	errs := make([]error, replicas)
	start := make(chan struct{})
	done := make(chan struct{})
	// Todas as réplicas precisam ver o token vencido antes de qualquer renovação. Sem esta barreira, uma
	// réplica atrasada (mais comum com o lock no Postgres) lia o cofre depois da renovação, saía pelo caminho
	// rápido sem passar pelo lock e não contava como "reused": 4 em vez de 5, de forma intermitente.
	var arrived sync.WaitGroup
	arrived.Add(replicas)
	lock := gatedLock{inner: env.RefreshLock, arrived: &arrived}
	for i := 0; i < replicas; i++ {
		replica := &ofb.ConsentTokens{C: env.Client, Vault: env.Consents.Vault, Lock: lock}
		go func(i int) {
			defer func() { done <- struct{}{} }()
			<-start
			tokens[i], errs[i] = replica.ForConsent(ctx, inst, *c)
		}(i)
	}
	close(start)
	for i := 0; i < replicas; i++ {
		<-done
	}
	for i := 0; i < replicas; i++ {
		if errs[i] != nil {
			t.Fatalf("réplica %d: %v", i, errs[i])
		}
		if tokens[i] != tokens[0] {
			t.Fatalf("réplicas com tokens diferentes: houve mais de uma renovação")
		}
	}
	if tokens[0] == before.AccessToken {
		t.Fatal("token não foi renovado")
	}
	eq(t, "status", get(t, api+"/api/v1/consents/"+id, user)["status"], any("AUTHORISED"))
	eq(t, "renovações", refreshes("renewed")-renewed0, 1.0)
	eq(t, "reaproveitadas", refreshes("reused")-reused0, float64(replicas-1))
}

// gatedLock segura cada réplica na porta do lock até todas chegarem, para que todas disputem a mesma
// renovação: exatamente uma renova e as outras reaproveitam o token.
type gatedLock struct {
	inner   app.RefreshLock
	arrived *sync.WaitGroup
}

func (g gatedLock) WithLock(ctx context.Context, id shared.ConsentID, fn func(ctx context.Context) error) error {
	g.arrived.Done()
	g.arrived.Wait()
	return g.inner.WithLock(ctx, id, fn)
}

// flagRunAll: a cobertura do contrato só faz sentido quando a suíte inteira roda (sem -run).
func flagRunAll() bool {
	f := flag.Lookup("test.run")
	return f == nil || f.Value.String() == ""
}

// Revogado no app do banco e com o access token vencido: o refresh recebe invalid_grant, a instituição sai
// da carteira como CONSENT_ENDED e a renovação é contada como "rejected".
func TestRefreshAfterRevocationInTheBankApp(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")
	bankB, _ := connect(t, "banco-b", user, `"INVESTIMENTOS"`, "approve")
	revokeInBankApp(t, "banco-b", externalID(t, bankB, user))
	rejected := func() float64 {
		return testutil.ToFloat64(env.Metrics.TokenRefreshes.WithLabelValues("banco-b", "rejected"))
	}
	before := rejected()

	offset.Store(int64(16 * time.Minute))
	defer offset.Store(0)
	st := map[string]string{}
	for _, s := range items(portfolio(t, user, ""), "sources") {
		st[s["institutionId"].(string)] = s["status"].(string)
	}
	eq(t, "banco-a", st["banco-a"], "OK")
	eq(t, "banco-b", st["banco-b"], "CONSENT_ENDED")
	eq(t, "renovações recusadas", rejected()-before, 1.0)
	eq(t, "consentimento", get(t, api+"/api/v1/consents/"+bankB, user)["status"], any("REJECTED"))
}

// Exemplars: do ponto no gráfico ao trace. Uma consolidação com traceparent conhecido precisa deixar o trace_id
// como exemplar no histograma HTTP da rota e no histograma das chamadas à transmissora (mTLS), e esse trace_id
// precisa ser o de spans gravados de verdade (o que o Tempo receberia).
func TestExemplarsLinkMetricsToTraces(t *testing.T) {
	user := newUser()
	connect(t, "banco-a", user, `"INVESTIMENTOS"`, "approve")

	traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
	req, _ := http.NewRequest("GET", api+"/api/v1/investments/portfolio", nil)
	req.Header.Set("X-User-Cpf", user)
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	res, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	for _, v := range contract.drain() {
		t.Errorf("contrato: %s", v)
	}

	// scrape em OpenMetrics, como o Prometheus/Alloy com exemplars ligados
	mreq, _ := http.NewRequest("GET", api+"/metrics", nil)
	mreq.Header.Set("Accept", "application/openmetrics-text; version=1.0.0")
	mres, err := http.DefaultClient.Do(mreq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(mres.Body)
	mres.Body.Close()
	if !strings.HasPrefix(mres.Header.Get("Content-Type"), "application/openmetrics-text") {
		t.Fatalf("content-type %q", mres.Header.Get("Content-Type"))
	}
	exemplar := regexp.MustCompile(`(?m)^(\w+)_bucket\{([^}]*)\} \S+ # \{([^}]*)\} `)
	spanOf := map[string]string{} // métrica → span_id do exemplar com o nosso trace
	for _, m := range exemplar.FindAllStringSubmatch(string(body), -1) {
		if !strings.Contains(m[3], `trace_id="`+traceID+`"`) {
			continue
		}
		if m[1] == "http_server_requests_seconds" && !strings.Contains(m[2], `route="/api/v1/investments/portfolio"`) {
			t.Errorf("exemplar do trace na rota errada: %s", m[2])
		}
		spanOf[m[1]] = regexp.MustCompile(`span_id="(\w+)"`).FindStringSubmatch(m[3])[1]
	}
	for _, metric := range []string{"http_server_requests_seconds", "ofci_transmitter_calls_seconds"} {
		if spanOf[metric] == "" {
			t.Fatalf("sem exemplar com trace_id=%s em %s", traceID, metric)
		}
	}

	// os exemplars apontam para spans que existem no trace: o da requisição e o de uma chamada à transmissora
	names := map[string]string{}
	for _, s := range spans.Ended() {
		if s.SpanContext().TraceID().String() == traceID {
			names[s.SpanContext().SpanID().String()] = s.Name()
		}
	}
	eq(t, "span do exemplar HTTP", names[spanOf["http_server_requests_seconds"]], "GET /api/v1/investments/portfolio")
	if !strings.HasPrefix(names[spanOf["ofci_transmitter_calls_seconds"]], "ofb ") {
		t.Fatalf("span do exemplar da transmissora: %q", names[spanOf["ofci_transmitter_calls_seconds"]])
	}
}
