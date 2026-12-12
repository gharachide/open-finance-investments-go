package investment

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Slice é uma fatia de alocação: valor bruto e participação no total.
type Slice struct {
	Key, Label string
	Amount     decimal.Decimal
	Share      decimal.Decimal
}

type LiquidityBucket string

const (
	Diaria       LiquidityBucket = "DIARIA"
	Ate1Ano      LiquidityBucket = "ATE_1_ANO"
	De1A3Anos    LiquidityBucket = "DE_1_A_3_ANOS"
	AcimaDe3Anos LiquidityBucket = "ACIMA_DE_3_ANOS"
)

var liquidityLabels = map[LiquidityBucket]string{
	Diaria: "Liquidez diária", Ate1Ano: "Vence em até 1 ano", De1A3Anos: "Vence em 1 a 3 anos", AcimaDe3Anos: "Vence em mais de 3 anos",
}

func (l LiquidityBucket) Label() string { return liquidityLabels[l] }

type Severity string

const (
	High   Severity = "HIGH"
	Medium Severity = "MEDIUM"
	Info   Severity = "INFO"
)

type AlertKind string

const (
	// FGCLimitExceeded: o mesmo emissor, somado em todas as instituições, passou do limite do FGC.
	FGCLimitExceeded AlertKind = "FGC_LIMIT_EXCEEDED"
	// IssuerConcentration: um único emissor privado concentra parte grande demais da carteira.
	IssuerConcentration AlertKind = "ISSUER_CONCENTRATION"
	MaturitySoon        AlertKind = "MATURITY_SOON"
	PositionAtLoss      AlertKind = "POSITION_AT_LOSS"
)

func (k AlertKind) Severity() Severity {
	switch k {
	case FGCLimitExceeded:
		return High
	case IssuerConcentration:
		return Medium
	}
	return Info
}

type Alert struct {
	Kind      AlertKind
	Message   string
	Issuer    *Issuer
	Amount    *decimal.Decimal
	Positions []string
}

// Profile é o perfil do investidor, com a alocação-alvo usada só na simulação de rebalanceamento.
type Profile string

const (
	Conservador Profile = "CONSERVADOR"
	Moderado    Profile = "MODERADO"
	Arrojado    Profile = "ARROJADO"
)

var profiles = map[Profile]struct {
	label  string
	target map[Product]int64
}{
	Conservador: {"Conservador", map[Product]int64{RendaFixaBancaria: 50, TesouroDireto: 35, RendaFixaCredito: 10, Fundos: 5, RendaVariavel: 0}},
	Moderado:    {"Moderado", map[Product]int64{RendaFixaBancaria: 30, TesouroDireto: 25, RendaFixaCredito: 15, Fundos: 15, RendaVariavel: 15}},
	Arrojado:    {"Arrojado", map[Product]int64{RendaFixaBancaria: 15, TesouroDireto: 15, RendaFixaCredito: 15, Fundos: 20, RendaVariavel: 35}},
}

func init() {
	for name, p := range profiles {
		var sum int64
		for _, v := range p.target {
			sum += v
		}
		if sum != 100 {
			panic(fmt.Sprintf("A alocação-alvo de %s precisa somar 100%%", name))
		}
	}
}

// ParseProfile valida o perfil.
func ParseProfile(s string) (Profile, bool) {
	_, ok := profiles[Profile(s)]
	return Profile(s), ok
}

func (p Profile) Label() string             { return profiles[p].label }
func (p Profile) Target(prod Product) int64 { return profiles[p].target[prod] }

// RebalanceMove: positivo é aportar na classe, negativo é reduzir.
type RebalanceMove struct {
	Product      Product
	CurrentShare decimal.Decimal
	TargetShare  decimal.Decimal
	Amount       decimal.Decimal
}

type Rebalancing struct {
	Profile Profile
	Moves   []RebalanceMove
	// FGCAdjustments vêm antes da alocação: tirar o excedente do FGC do emissor concentrado.
	FGCAdjustments []Alert
}

var (
	// FGCLimit é o limite do FGC por CPF, por instituição ou conglomerado.
	FGCLimit                 = decimal.RequireFromString("250000.00")
	IssuerConcentrationLimit = decimal.RequireFromString("0.20")
	RebalanceTolerance       = decimal.RequireFromString("0.05")
)

const MaturityWindowDays = 30

var dailyLiquidity = map[Product]bool{TesouroDireto: true, Fundos: true, RendaVariavel: true}

// Analysis é a análise que só existe depois da consolidação: cada banco enxerga a própria fatia, mas o
// limite do FGC e o risco de emissor são por CPF e por emissor, somando todas as instituições.
type Analysis struct {
	Positions   []Position
	AsOf        time.Time
	Invested    decimal.Decimal
	Gross       decimal.Decimal
	Net         decimal.Decimal
	Taxes       decimal.Decimal
	GrossReturn decimal.Decimal
	NetReturn   decimal.Decimal

	ByProduct     []Slice
	ByInstitution []Slice
	ByIndexer     []Slice
	ByLiquidity   []Slice
	// ByIssuer é a exposição por emissor privado (sem Tesouro e sem fundos, que já são diversificados).
	ByIssuer []Slice
	Alerts   []Alert
}

// Analyze calcula tudo de uma vez (o objeto é imutável depois de criado).
func Analyze(positions []Position, asOf time.Time) Analysis {
	asOf = asOf.UTC()
	a := Analysis{Positions: positions, AsOf: Date(asOf.Year(), asOf.Month(), asOf.Day())}
	for _, p := range positions {
		a.Invested = a.Invested.Add(p.Invested)
		a.Gross = a.Gross.Add(p.Gross)
		a.Net = a.Net.Add(p.Net)
		a.Taxes = a.Taxes.Add(p.Taxes())
	}
	a.GrossReturn = Ratio(a.Gross.Sub(a.Invested), a.Invested)
	a.NetReturn = Ratio(a.Net.Sub(a.Invested), a.Invested)

	a.ByProduct = a.slices(positions, func(p Position) (string, string) { return string(p.Product), p.Product.Label() })
	a.ByInstitution = a.slices(positions, func(p Position) (string, string) { return string(p.InstitutionID), string(p.InstitutionID) })
	a.ByIndexer = a.slices(positions, func(p Position) (string, string) { return string(p.Indexer), p.Indexer.Label() })
	a.ByLiquidity = a.slices(positions, func(p Position) (string, string) {
		l := a.LiquidityOf(p)
		return string(l), l.Label()
	})
	private := filter(positions, func(p Position) bool { return !p.Issuer.IsSovereign() && p.Product != Fundos })
	a.ByIssuer = a.slices(private, func(p Position) (string, string) {
		// rótulo = nome do primeiro emissor com essa chave, como no Kotlin
		first := positions[slices.IndexFunc(positions, func(q Position) bool { return q.Issuer.Key() == p.Issuer.Key() })]
		return p.Issuer.Key(), first.Issuer.Name
	})
	a.Alerts = slices.Concat(a.fgcAlerts(), a.concentrationAlerts(), a.maturityAlerts(), a.lossAlerts())
	return a
}

// LiquidityOf classifica a posição por prazo de resgate.
func (a Analysis) LiquidityOf(p Position) LiquidityBucket {
	if p.DueDate == nil || dailyLiquidity[p.Product] {
		return Diaria
	}
	days := DaysBetween(a.AsOf, *p.DueDate)
	switch {
	case days <= 365:
		return Ate1Ano
	case days <= 3*365:
		return De1A3Anos
	default:
		return AcimaDe3Anos
	}
}

// Rebalance simula o rebalanceamento: só sugere o que está mais de 5 pontos fora do alvo.
func (a Analysis) Rebalance(profile Profile) Rebalancing {
	current := map[Product]decimal.Decimal{}
	for _, s := range a.ByProduct {
		current[Product(s.Key)] = s.Share
	}
	var moves []RebalanceMove
	for _, prod := range Products {
		share := current[prod]
		target := decimal.NewFromInt(profile.Target(prod)).Shift(-2)
		if target.Sub(share).Abs().LessThanOrEqual(RebalanceTolerance) {
			continue
		}
		moves = append(moves, RebalanceMove{prod, share, target, target.Sub(share).Mul(a.Gross).RoundBank(2)})
	}
	return Rebalancing{Profile: profile, Moves: moves, FGCAdjustments: filter(a.Alerts, func(al Alert) bool { return al.Kind == FGCLimitExceeded })}
}

func (a Analysis) fgcAlerts() []Alert {
	var out []Alert
	for _, g := range groupBy(filter(a.Positions, Position.FGCCovered), func(p Position) string { return p.Issuer.Key() }) {
		issuer := g.items[0].Issuer
		covered := sum(g.items, func(p Position) decimal.Decimal { return p.Gross })
		if covered.LessThanOrEqual(FGCLimit) {
			continue
		}
		var insts []string
		for _, p := range g.items {
			if !slices.Contains(insts, string(p.InstitutionID)) {
				insts = append(insts, string(p.InstitutionID))
			}
		}
		slices.Sort(insts)
		where := "em " + insts[0]
		if len(insts) > 1 {
			where = "somando " + strings.Join(insts, " e ")
		}
		excess := covered.Sub(FGCLimit)
		out = append(out, Alert{
			Kind: FGCLimitExceeded,
			Message: fmt.Sprintf("R$ %s em %s %s: R$ %s acima do limite de R$ 250.000,00 do FGC por CPF e por instituição",
				Money(covered), issuer.Name, where, Money(excess)),
			Issuer: &issuer, Amount: &excess, Positions: ids(g.items),
		})
	}
	return out
}

func (a Analysis) concentrationAlerts() []Alert {
	var out []Alert
	for _, s := range a.ByIssuer {
		if !s.Share.GreaterThan(IssuerConcentrationLimit) {
			continue
		}
		held := filter(a.Positions, func(p Position) bool { return p.Issuer.Key() == s.Key })
		issuer := held[0].Issuer
		amount := s.Amount
		out = append(out, Alert{
			Kind:    IssuerConcentration,
			Message: fmt.Sprintf("%s concentra %s da carteira (limite sugerido: %s)", s.Label, Percent(s.Share), Percent(IssuerConcentrationLimit)),
			Issuer:  &issuer, Amount: &amount, Positions: ids(held),
		})
	}
	return out
}

func (a Analysis) maturityAlerts() []Alert {
	var out []Alert
	for _, p := range a.Positions {
		if p.DueDate == nil || p.DueDate.Before(a.AsOf) || DaysBetween(a.AsOf, *p.DueDate) > MaturityWindowDays {
			continue
		}
		issuer, gross := p.Issuer, p.Gross
		out = append(out, Alert{
			Kind: MaturitySoon, Message: fmt.Sprintf("%s vence em %s", p.Name, p.DueDate.Format(time.DateOnly)),
			Issuer: &issuer, Amount: &gross, Positions: []string{p.InvestmentID},
		})
	}
	return out
}

func (a Analysis) lossAlerts() []Alert {
	var out []Alert
	for _, p := range a.Positions {
		if !p.GrossGain().IsNegative() {
			continue
		}
		issuer, gain := p.Issuer, p.GrossGain()
		out = append(out, Alert{
			Kind:    PositionAtLoss,
			Message: fmt.Sprintf("%s está %s abaixo do custo de compra", p.Name, Percent(p.GrossReturn().Abs())),
			Issuer:  &issuer, Amount: &gain, Positions: []string{p.InvestmentID},
		})
	}
	return out
}

func (a Analysis) slices(ps []Position, naming func(Position) (string, string)) []Slice {
	groups := groupBy(ps, func(p Position) string { k, _ := naming(p); return k })
	out := make([]Slice, 0, len(groups))
	for _, g := range groups {
		_, label := naming(g.items[0])
		amount := sum(g.items, func(p Position) decimal.Decimal { return p.Gross })
		out = append(out, Slice{Key: g.key, Label: label, Amount: amount, Share: Ratio(amount, a.Gross)})
	}
	// estável, como o sortedByDescending do Kotlin: empates mantêm a ordem de chegada
	slices.SortStableFunc(out, func(x, y Slice) int { return -x.Amount.Cmp(y.Amount) })
	return out
}

type group[T any] struct {
	key   string
	items []T
}

// groupBy preserva a ordem da primeira ocorrência (como o groupBy do Kotlin, que usa LinkedHashMap).
func groupBy[T any](xs []T, key func(T) string) []group[T] {
	var out []group[T]
	index := map[string]int{}
	for _, x := range xs {
		k := key(x)
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			out = append(out, group[T]{key: k})
		}
		out[i].items = append(out[i].items, x)
	}
	return out
}

func filter[T any](xs []T, keep func(T) bool) []T {
	var out []T
	for _, x := range xs {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

func sum[T any](xs []T, f func(T) decimal.Decimal) decimal.Decimal {
	total := decimal.Zero
	for _, x := range xs {
		total = total.Add(f(x))
	}
	return total
}

func ids(ps []Position) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.InvestmentID
	}
	return out
}

// Money formata em pt-BR com 2 casas (arredondamento bancário): 302303.5 -> "302.303,50".
func Money(v decimal.Decimal) string {
	s := v.RoundBank(2).StringFixed(2)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, r := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	out := b.String() + "," + frac
	if neg {
		out = "-" + out
	}
	return out
}

// Percent formata uma fração como porcentagem com 1 casa: 0.4592 -> "45,9%".
func Percent(v decimal.Decimal) string {
	return strings.Replace(v.Shift(2).RoundBank(1).StringFixed(1), ".", ",", 1) + "%"
}
