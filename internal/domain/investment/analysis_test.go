package investment

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

var (
	today   = Date(2026, 12, 1)
	bankC   = Issuer{"Banco C S.A.", "44555666000164"}
	bankA   = Issuer{"Banco A S.A.", "11222333000181"}
	tesouro = Issuer{"Tesouro Nacional", ""}
)

type opt func(*Position)

func inst(i string) opt { return func(p *Position) { p.InstitutionID = shared.InstitutionID(i) } }
func product(pr Product, typ string) opt {
	return func(p *Position) { p.Product, p.InvestmentType, p.Name = pr, typ, typ+" "+p.InvestmentID }
}
func issuer(i Issuer) opt { return func(p *Position) { p.Issuer = i } }
func invested(v string) opt {
	return func(p *Position) { p.Invested, p.Gross, p.Net = d(v), d(v), d(v) }
}
func gross(v string) opt         { return func(p *Position) { p.Gross, p.Net = d(v), d(v) } }
func due(t *time.Time) opt       { return func(p *Position) { p.DueDate = t } }
func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }
func ptr(t time.Time) *time.Time { return &t }

func position(id string, opts ...opt) Position {
	p := Position{
		InstitutionID: "banco-a", InvestmentID: id, Product: RendaFixaBancaria, InvestmentType: "CDB", Name: "CDB " + id,
		Issuer: bankC, Indexer: CDI, PurchaseDate: today.AddDate(-1, 0, 0), DueDate: ptr(today.AddDate(2, 0, 0)),
		Invested: d("100000.00"), Gross: d("100000.00"), Net: d("100000.00"),
	}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func alertsOf(a Analysis, k AlertKind) []Alert {
	var out []Alert
	for _, al := range a.Alerts {
		if al.Kind == k {
			out = append(out, al)
		}
	}
	return out
}

func eq(t *testing.T, got, want decimal.Decimal) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFGCMesmoEmissorEmDoisBancosPassaDoLimite(t *testing.T) {
	a := Analyze([]Position{
		position("a", inst("banco-a"), invested("160000.00"), gross("180000.00")),
		position("p", inst("banco-b"), invested("110000.00"), gross("120000.00")),
		position("t", product(TesouroDireto, "TESOURO_SELIC"), issuer(tesouro), invested("700000.00")),
	}, today)
	fgc := alertsOf(a, FGCLimitExceeded)
	if len(fgc) != 1 {
		t.Fatalf("%+v", a.Alerts)
	}
	eq(t, *fgc[0].Amount, d("50000.00"))
	if !strings.Contains(fgc[0].Message, "somando banco-a e banco-b") || !slices.Equal(fgc[0].Positions, []string{"a", "p"}) {
		t.Fatal(fgc[0].Message)
	}
	if !strings.HasPrefix(fgc[0].Message, "R$ 300.000,00 em Banco C S.A. somando banco-a e banco-b: R$ 50.000,00 acima do limite de R$ 250.000,00") {
		t.Fatal(fgc[0].Message)
	}
	if len(alertsOf(Analyze([]Position{position("a", gross("180000.00"))}, today), FGCLimitExceeded)) != 0 {
		t.Fatal("um banco só, abaixo do limite")
	}
}

func TestFGCNaoCobreDebentureCRAFundosNemTesouro(t *testing.T) {
	a := Analyze([]Position{
		position("d", product(RendaFixaCredito, "DEBENTURE"), invested("300000.00")),
		position("lci", product(RendaFixaBancaria, "LCI"), issuer(bankA), invested("260000.00")),
	}, today)
	fgc := alertsOf(a, FGCLimitExceeded)
	if len(fgc) != 1 || *fgc[0].Issuer != bankA {
		t.Fatalf("%+v", fgc)
	}
}

func TestConcentracaoIgnoraTesouro(t *testing.T) {
	a := Analyze([]Position{
		position("t", product(TesouroDireto, "TESOURO_IPCA"), issuer(tesouro), invested("800000.00")),
		position("a", issuer(bankA)), position("l", issuer(bankC)),
	}, today)
	if len(alertsOf(a, IssuerConcentration)) != 0 {
		t.Fatal("Tesouro é risco soberano")
	}
	c := Analyze([]Position{position("a", issuer(bankA)), position("l", issuer(bankC), invested("300000.00"))}, today)
	var found *Alert
	for _, al := range alertsOf(c, IssuerConcentration) {
		if *al.Issuer == bankC {
			found = &al
		}
	}
	if found == nil || !strings.Contains(found.Message, "75,0%") || !strings.Contains(found.Message, "(limite sugerido: 20,0%)") {
		t.Fatalf("%+v", c.Alerts)
	}
}

func TestTotaisRentabilidadeEAlocacoes(t *testing.T) {
	a := Analyze([]Position{
		position("a", invested("100000.00"), gross("110000.00")),
		position("acao", product(RendaVariavel, "ACAO"), invested("50000.00"), gross("40000.00"), due(nil)),
	}, today)
	eq(t, a.Invested, d("150000.00"))
	eq(t, a.Gross, d("150000.00"))
	if !a.GrossReturn.IsZero() {
		t.Fatal(a.GrossReturn)
	}
	total := decimal.Zero
	for _, s := range a.ByProduct {
		total = total.Add(s.Share)
	}
	eq(t, total, d("1.0000"))
	loss := alertsOf(a, PositionAtLoss)
	if len(loss) != 1 || !strings.Contains(loss[0].Message, "20,0%") {
		t.Fatalf("%+v", loss)
	}
	if r := a.Positions[0].AnnualizedReturn(today); r == nil || !r.GreaterThan(d("0.09")) {
		t.Fatalf("anualizado = %v", r)
	}
	if r := position("x", product(RendaFixaBancaria, "CDB")).AnnualizedReturn(today.AddDate(-1, 0, 20)); r != nil {
		t.Fatal("menos de 30 dias não anualiza")
	}
}

func TestLiquidezEVencimentoProximo(t *testing.T) {
	a := Analyze([]Position{
		position("curto", due(ptr(today.AddDate(0, 0, 20)))),
		position("medio", due(ptr(today.AddDate(2, 0, 0)))),
		position("longo", due(ptr(today.AddDate(5, 0, 0)))),
		position("t", product(TesouroDireto, "TESOURO_SELIC"), issuer(tesouro), due(ptr(today.AddDate(5, 0, 0)))),
		position("hoje", due(ptr(today))),
	}, today.Add(15*time.Hour)) // hora do dia não pode tirar o vencimento de hoje da janela
	var keys []string
	for _, s := range a.ByLiquidity {
		keys = append(keys, s.Key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"ACIMA_DE_3_ANOS", "ATE_1_ANO", "DE_1_A_3_ANOS", "DIARIA"}) {
		t.Fatal(keys)
	}
	m := alertsOf(a, MaturitySoon)
	if len(m) != 2 || m[0].Positions[0] != "curto" || m[1].Positions[0] != "hoje" || !strings.Contains(m[0].Message, "vence em 2026-12-21") {
		t.Fatalf("%+v", m)
	}
}

func TestRebalanceamento(t *testing.T) {
	a := Analyze([]Position{
		position("cdb", invested("900000.00")),
		position("t", product(TesouroDireto, "TESOURO_SELIC"), issuer(tesouro), invested("100000.00")),
	}, today)
	plan := a.Rebalance(Moderado)
	var prods []Product
	total := decimal.Zero
	for _, m := range plan.Moves {
		prods = append(prods, m.Product)
		total = total.Add(m.Amount)
	}
	if !slices.Equal(prods, Products) {
		t.Fatal(prods)
	}
	eq(t, plan.Moves[0].Amount, d("-600000.00"))
	eq(t, total, d("0.00"))
	if len(plan.FGCAdjustments) != 1 {
		t.Fatal("ajuste do FGC antes de tudo")
	}
}

func TestReadableWithEFGC(t *testing.T) {
	perms, _ := consent.PermissionsFor([]consent.DataGroup{consent.GroupInvestimentos})
	if !slices.Equal(ReadableWith(perms), Products) {
		t.Fatal("todos os produtos")
	}
	contas, _ := consent.PermissionsFor([]consent.DataGroup{consent.GroupContas})
	if len(ReadableWith(contas)) != 0 {
		t.Fatal("contas não lê investimentos")
	}
	if position("x", product(RendaFixaCredito, "CDB")).FGCCovered() || !position("x", product(RendaFixaBancaria, "LCA")).FGCCovered() {
		t.Fatal("cobertura do FGC")
	}
}

func TestFormatacaoPtBR(t *testing.T) {
	cases := map[string]string{"302303.5": "302.303,50", "52303.505": "52.303,50", "0": "0,00", "-1234.5": "-1.234,50", "1000000": "1.000.000,00"}
	for in, want := range cases {
		if got := Money(d(in)); got != want {
			t.Errorf("Money(%s) = %s, want %s", in, got, want)
		}
	}
	if Percent(d("0.4592")) != "45,9%" || Percent(d("0.20")) != "20,0%" || Percent(d("0.13275")) != "13,3%" {
		t.Fatal(Percent(d("0.4592")), Percent(d("0.13275")))
	}
}
