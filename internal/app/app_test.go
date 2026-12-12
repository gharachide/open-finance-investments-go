package app_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/memory"
	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

var (
	now   = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	owner = shared.MustCPF("529.982.247-25")
	other = shared.MustCPF("111.444.777-35")
)

type directory struct{}

func (directory) All() []app.Institution {
	return []app.Institution{
		{ID: "banco-a", Name: "Banco A", CNPJ: "11222333000181", Issuer: "http://localhost/banco-a", APIBaseURL: "http://localhost/banco-a/open-banking"},
		{ID: "banco-b", Name: "Banco B", CNPJ: "22333444000172", Issuer: "http://localhost/banco-b", APIBaseURL: "http://localhost/banco-b/open-banking"},
	}
}
func (d directory) Find(id shared.InstitutionID) (app.Institution, bool) {
	for _, i := range d.All() {
		if i.ID == id {
			return i, true
		}
	}
	return app.Institution{}, false
}

// fakeGateway simula a transmissora.
type fakeGateway struct {
	mu       sync.Mutex
	remote   map[string]app.RemoteConsent
	calls    []string
	fetchErr error
}

func (g *fakeGateway) log(s string) { g.mu.Lock(); g.calls = append(g.calls, s); g.mu.Unlock() }

func (g *fakeGateway) CreateConsent(_ context.Context, inst app.Institution, r app.ConsentCreation) (app.RemoteConsent, error) {
	g.log("create")
	rc := app.RemoteConsent{ExternalID: "urn:" + string(inst.ID) + ":" + shared.NewConsentID().String(), Status: consent.AwaitingAuthorisation, Permissions: r.Permissions}
	g.mu.Lock()
	g.remote[rc.ExternalID] = rc
	g.mu.Unlock()
	return rc, nil
}
func (g *fakeGateway) FetchConsent(_ context.Context, _ app.Institution, ext string) (app.RemoteConsent, error) {
	g.log("fetch")
	if g.fetchErr != nil {
		return app.RemoteConsent{}, g.fetchErr
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.remote[ext], nil
}
func (g *fakeGateway) RevokeConsent(context.Context, app.Institution, string) error {
	g.log("revoke")
	return nil
}
func (g *fakeGateway) AuthorizationURL(_ context.Context, inst app.Institution, _ consent.Consent, s auth.Session) (*url.URL, error) {
	g.log("par")
	return url.Parse(inst.Issuer + "/auth/authorize?request_uri=x&state=" + s.State)
}
func (g *fakeGateway) ExchangeCode(context.Context, app.Institution, string, auth.Session) (auth.TokenSet, error) {
	g.log("token")
	return auth.TokenSet{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.Add(15 * time.Minute), Scope: "openid"}, nil
}
func (g *fakeGateway) ExtendConsent(context.Context, app.Institution, consent.Consent, time.Time, app.CustomerContext) (app.RemoteConsent, error) {
	g.log("extend")
	return app.RemoteConsent{}, nil
}
func (g *fakeGateway) setRemote(ext string, st consent.Status, rej *consent.Rejection) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rc := g.remote[ext]
	rc.Status, rc.Rejection = st, rej
	g.remote[ext] = rc
}

type recorder struct {
	mu     sync.Mutex
	events []consent.Event
	runs   []app.PortfolioResult
}

func (r *recorder) Transitioned(_ context.Context, _ consent.Consent, t consent.Transition) {
	r.mu.Lock()
	r.events = append(r.events, t.Event)
	r.mu.Unlock()
}
func (r *recorder) Consolidated(_ context.Context, res app.PortfolioResult) {
	r.runs = append(r.runs, res)
}

type env struct {
	ctx   *app.ConsentContext
	gw    *fakeGateway
	rec   *recorder
	vault *memory.Vault
	clock *time.Time
}

func newEnv() *env {
	clock := now
	e := &env{gw: &fakeGateway{remote: map[string]app.RemoteConsent{}}, rec: &recorder{}, vault: memory.NewVault(), clock: &clock}
	e.ctx = &app.ConsentContext{
		Directory: directory{}, Gateway: e.gw, Consents: memory.NewConsents(), Sessions: memory.NewSessions(),
		Vault: e.vault, Events: e.rec, Clock: func() time.Time { return *e.clock },
	}
	return e
}

// connect percorre a jornada inteira e devolve o consentimento autorizado.
func (e *env) connect(t *testing.T, who shared.CPF, inst shared.InstitutionID, groups ...consent.DataGroup) consent.Consent {
	t.Helper()
	res, err := e.ctx.RequestConsent(context.Background(), app.RequestConsentCommand{who, inst, groups, now.Add(90 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	e.gw.setRemote(res.Consent.ExternalID, consent.Authorised, nil)
	c, err := e.ctx.CompleteAuthorization(context.Background(), app.CompleteAuthorizationCommand{State: res.AuthorizationURL.Query().Get("state"), Code: "code"})
	if err != nil || c.Status != consent.Authorised {
		t.Fatalf("%v %v", c.Status, err)
	}
	return c
}

func TestJornadaCompletaPublicaEventosEGuardaTokens(t *testing.T) {
	e := newEnv()
	c := e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	if !slices.Equal(e.rec.events, []consent.Event{consent.EventRequested, consent.EventAuthorised}) {
		t.Fatal(e.rec.events)
	}
	if ts, _ := e.vault.Find(context.Background(), c.ID); ts == nil || ts.AccessToken != "at" {
		t.Fatal("tokens não guardados")
	}
	if !slices.Equal(e.gw.calls, []string{"create", "par", "token", "fetch"}) {
		t.Fatal(e.gw.calls)
	}
}

func TestUsuarioRecusaSemTrocarCode(t *testing.T) {
	e := newEnv()
	res, _ := e.ctx.RequestConsent(context.Background(), app.RequestConsentCommand{owner, "banco-a", []consent.DataGroup{consent.GroupContas}, now.Add(time.Hour)})
	c, err := e.ctx.CompleteAuthorization(context.Background(), app.CompleteAuthorizationCommand{State: res.AuthorizationURL.Query().Get("state"), Error: "access_denied"})
	if err != nil || c.Status != consent.Rejected || c.Rejection.Reason != consent.CustomerManuallyRejected || slices.Contains(e.gw.calls, "token") {
		t.Fatal(c.Status, err, e.gw.calls)
	}
}

func TestStateReutilizadoEIssDivergenteSaoRecusados(t *testing.T) {
	e := newEnv()
	res, _ := e.ctx.RequestConsent(context.Background(), app.RequestConsentCommand{owner, "banco-a", []consent.DataGroup{consent.GroupContas}, now.Add(time.Hour)})
	state := res.AuthorizationURL.Query().Get("state")
	_, err := e.ctx.CompleteAuthorization(context.Background(), app.CompleteAuthorizationCommand{State: state, Code: "c", Issuer: "http://evil"})
	if shared.KindOf(err) != shared.KindInvalidAuthorization {
		t.Fatal(err)
	}
	_, err = e.ctx.CompleteAuthorization(context.Background(), app.CompleteAuthorizationCommand{State: state, Code: "c"})
	if shared.KindOf(err) != shared.KindInvalidAuthorization {
		t.Fatal("state é de uso único", err)
	}
}

func TestRevogarApagaTokensERenovarValidaAntesDoBanco(t *testing.T) {
	e := newEnv()
	c := e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	if _, err := e.ctx.ExtendConsent(context.Background(), owner, c.ID, c.ExpiresAt.Add(-time.Hour), app.CustomerContext{}); shared.KindOf(err) != shared.KindInvalidRequest {
		t.Fatal(err)
	}
	if slices.Contains(e.gw.calls, "extend") {
		t.Fatal("não deveria chamar o banco")
	}
	if _, err := e.ctx.RevokeConsent(context.Background(), other, c.ID); shared.KindOf(err) != shared.KindNotFound {
		t.Fatal("outro usuário não enxerga")
	}
	r, err := e.ctx.RevokeConsent(context.Background(), owner, c.ID)
	if err != nil || r.LastTransition().Event != consent.EventRevokedByUser {
		t.Fatal(err)
	}
	if ts, _ := e.vault.Find(context.Background(), c.ID); ts != nil {
		t.Fatal("tokens devem ser apagados")
	}
	if _, err := e.ctx.RevokeConsent(context.Background(), owner, c.ID); shared.KindOf(err) != shared.KindInvalidConsentState {
		t.Fatal("encerrado não pode ser revogado de novo")
	}
}

func TestJobDeSincronizacaoDetectaRevogacaoNoAppDoBancoEExpiracoes(t *testing.T) {
	e := newEnv()
	c := e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	pending, _ := e.ctx.RequestConsent(context.Background(), app.RequestConsentCommand{owner, "banco-b", []consent.DataGroup{consent.GroupContas}, now.Add(time.Hour)})
	e.gw.setRemote(c.ExternalID, consent.Rejected, &consent.Rejection{Reason: consent.CustomerManuallyRevoked, RejectedBy: consent.ByUser})
	*e.clock = now.Add(61 * time.Minute)
	res, err := e.ctx.SyncConsents(context.Background(), 200)
	if err != nil || res != (app.SyncResult{Checked: 2, Changed: 2}) {
		t.Fatalf("%+v %v", res, err)
	}
	got, _ := e.ctx.GetConsent(context.Background(), owner, c.ID)
	if got.LastTransition().Event != consent.EventRevokedAtTransmitter {
		t.Fatal(got.LastTransition().Event)
	}
	p, _ := e.ctx.GetConsent(context.Background(), owner, pending.Consent.ID)
	if p.Rejection.Reason != consent.ConsentExpired {
		t.Fatal(p.Rejection)
	}
}

// ---------- consolidação ----------

type fakeInvestments struct {
	mu       sync.Mutex
	behavior map[shared.InstitutionID]func() ([]investment.Position, error)
	asked    map[shared.InstitutionID][]investment.Product
}

func (f *fakeInvestments) Positions(_ context.Context, inst app.Institution, _ consent.Consent, products []investment.Product) ([]investment.Position, error) {
	f.mu.Lock()
	f.asked[inst.ID] = products
	fn := f.behavior[inst.ID]
	f.mu.Unlock()
	return fn()
}

func cdb(inst shared.InstitutionID, amount string) investment.Position {
	v := decimal.RequireFromString(amount)
	due := investment.Date(2028, 6, 2)
	return investment.Position{
		InstitutionID: inst, InvestmentID: "cdb-" + string(inst), Product: investment.RendaFixaBancaria, InvestmentType: "CDB",
		Name: "CDB Banco C", Issuer: investment.Issuer{Name: "Banco C S.A.", CNPJ: "44555666000164"}, Indexer: investment.CDI,
		RateDescription: "120% do CDI", PurchaseDate: investment.Date(2025, 6, 2), DueDate: &due, Invested: v, Gross: v, Net: v,
	}
}

func newPortfolio(e *env) (*app.Portfolio, *fakeInvestments) {
	f := &fakeInvestments{behavior: map[shared.InstitutionID]func() ([]investment.Position, error){}, asked: map[shared.InstitutionID][]investment.Product{}}
	return &app.Portfolio{Ctx: e.ctx, Gateway: f, Events: e.rec}, f
}

func TestConsolidaAsDuasInstituicoesELeSoOQueOConsentimentoPermite(t *testing.T) {
	e := newEnv()
	p, f := newPortfolio(e)
	e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	e.connect(t, owner, "banco-b", consent.GroupInvestimentos)
	e.connect(t, owner, "banco-b", consent.GroupContas) // sem investimentos: ignorado
	f.behavior["banco-a"] = func() ([]investment.Position, error) { return []investment.Position{cdb("banco-a", "180000.00")}, nil }
	f.behavior["banco-b"] = func() ([]investment.Position, error) { return []investment.Position{cdb("banco-b", "120000.00")}, nil }

	res, err := p.Consolidate(context.Background(), owner)
	if err != nil || !res.Complete() || !res.Analysis.Gross.Equal(decimal.RequireFromString("300000")) {
		t.Fatalf("%+v %v", res, err)
	}
	var kinds []investment.AlertKind
	for _, a := range res.Analysis.Alerts {
		kinds = append(kinds, a.Kind)
	}
	if !slices.Equal(kinds, []investment.AlertKind{investment.FGCLimitExceeded, investment.IssuerConcentration}) {
		t.Fatal(kinds)
	}
	if !slices.Equal(f.asked["banco-a"], investment.Products) || len(e.rec.runs) != 1 || res.Outcome() != "complete" {
		t.Fatal("produtos pedidos ou evento")
	}
}

func TestInstituicaoForaDoArNaoDerrubaACarteira(t *testing.T) {
	e := newEnv()
	p, f := newPortfolio(e)
	e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	e.connect(t, owner, "banco-b", consent.GroupInvestimentos)
	f.behavior["banco-a"] = func() ([]investment.Position, error) { return []investment.Position{cdb("banco-a", "180000.00")}, nil }
	f.behavior["banco-b"] = func() ([]investment.Position, error) { return nil, errors.New("HTTP 503 em funds:list") }

	res, _ := p.Consolidate(context.Background(), owner)
	if res.Complete() || res.Sources[0].Status != app.SourceOK || res.Sources[1].Status != app.SourceUnavailable || res.Outcome() != "partial" {
		t.Fatalf("%+v", res.Sources)
	}
	if !res.Analysis.Gross.Equal(decimal.RequireFromString("180000")) {
		t.Fatal(res.Analysis.Gross)
	}
}

func TestRevogadoNoAppDoBancoSaiDaCarteira(t *testing.T) {
	e := newEnv()
	p, f := newPortfolio(e)
	e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	b := e.connect(t, owner, "banco-b", consent.GroupInvestimentos)
	f.behavior["banco-a"] = func() ([]investment.Position, error) { return []investment.Position{cdb("banco-a", "180000.00")}, nil }
	f.behavior["banco-b"] = func() ([]investment.Position, error) { return nil, app.ErrConsentRejectedAtTransmitter }
	e.gw.setRemote(b.ExternalID, consent.Rejected, &consent.Rejection{Reason: consent.CustomerManuallyRevoked, RejectedBy: consent.ByUser})

	res, _ := p.Consolidate(context.Background(), owner)
	if res.Sources[1].Status != app.SourceConsentEnded {
		t.Fatalf("%+v", res.Sources)
	}
	got, _ := e.ctx.GetConsent(context.Background(), owner, b.ID)
	if got.Status != consent.Rejected {
		t.Fatal(got.Status)
	}
	res, _ = p.Consolidate(context.Background(), owner)
	if len(res.Sources) != 1 || res.Sources[0].InstitutionID != "banco-a" {
		t.Fatal("banco-b deveria sair da carteira")
	}
}

func Test401ComFalhaNaConfirmacaoViraIndisponivelSemDerrubarTudo(t *testing.T) {
	e := newEnv()
	p, f := newPortfolio(e)
	e.connect(t, owner, "banco-a", consent.GroupInvestimentos)
	f.behavior["banco-a"] = func() ([]investment.Position, error) { return nil, app.ErrConsentRejectedAtTransmitter }
	e.gw.fetchErr = errors.New("timeout")
	res, err := p.Consolidate(context.Background(), owner)
	if err != nil || res.Sources[0].Status != app.SourceUnavailable {
		t.Fatalf("%+v %v", res.Sources, err)
	}
}

func TestSemConsentimentoDeInvestimentosCarteiraVazia(t *testing.T) {
	e := newEnv()
	p, f := newPortfolio(e)
	e.connect(t, owner, "banco-a", consent.GroupContas)
	res, _ := p.Consolidate(context.Background(), owner)
	if len(res.Sources) != 0 || !res.Analysis.Gross.IsZero() || len(f.asked) != 0 || res.Outcome() != "empty" {
		t.Fatal("não deveria chamar ninguém")
	}
}
