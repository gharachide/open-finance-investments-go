// Package investment é o domínio da carteira consolidada: posições lidas das cinco APIs de
// investimentos do Open Finance Brasil e a análise que só existe depois de somar todas as instituições.
package investment

import (
	"math"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// Product é uma das cinco APIs de investimentos (fase 4). Cada uma tem a própria permissão no
// consentimento e o próprio escopo OAuth, e responde em /{api}/v1/investments.
type Product string

const (
	RendaFixaBancaria Product = "RENDA_FIXA_BANCARIA"
	RendaFixaCredito  Product = "RENDA_FIXA_CREDITO"
	TesouroDireto     Product = "TESOURO_DIRETO"
	Fundos            Product = "FUNDOS"
	RendaVariavel     Product = "RENDA_VARIAVEL"
)

// Products na ordem canônica (a mesma do enum Kotlin; a ordem importa para o rebalanceamento).
var Products = []Product{RendaFixaBancaria, RendaFixaCredito, TesouroDireto, Fundos, RendaVariavel}

type productInfo struct {
	label, api string
	permission consent.Permission
}

var productInfos = map[Product]productInfo{
	RendaFixaBancaria: {"Renda fixa bancária", "bank-fixed-incomes", consent.BankFixedIncomesRead},
	RendaFixaCredito:  {"Crédito privado", "credit-fixed-incomes", consent.CreditFixedIncomesRead},
	TesouroDireto:     {"Tesouro Direto", "treasure-titles", consent.TreasureTitlesRead},
	Fundos:            {"Fundos de investimento", "funds", consent.FundsRead},
	RendaVariavel:     {"Renda variável", "variable-incomes", consent.VariableIncomesRead},
}

func (p Product) Label() string                  { return productInfos[p].label }
func (p Product) API() string                    { return productInfos[p].api }
func (p Product) Permission() consent.Permission { return productInfos[p].permission }

// Scope é o escopo OAuth, com o mesmo nome da API, como na especificação.
func (p Product) Scope() string { return productInfos[p].api }

// ReadableWith devolve os produtos que o conjunto de permissões permite ler, na ordem canônica.
func ReadableWith(perms consent.PermissionSet) []Product {
	var out []Product
	for _, p := range Products {
		if perms.Has(p.Permission()) {
			out = append(out, p)
		}
	}
	return out
}

// Indexer da remuneração.
type Indexer string

const (
	CDI         Indexer = "CDI"
	Selic       Indexer = "SELIC"
	IPCA        Indexer = "IPCA"
	PreFixado   Indexer = "PRE_FIXADO"
	NaoSeAplica Indexer = "NAO_SE_APLICA"
)

var indexerLabels = map[Indexer]string{CDI: "CDI", Selic: "Selic", IPCA: "IPCA", PreFixado: "Prefixado", NaoSeAplica: "Sem indexador"}

// ParseIndexer cai em NAO_SE_APLICA para valores desconhecidos.
func ParseIndexer(s string) Indexer {
	if _, ok := indexerLabels[Indexer(s)]; ok {
		return Indexer(s)
	}
	return NaoSeAplica
}

func (i Indexer) Label() string { return indexerLabels[i] }

// Issuer é quem deve o dinheiro: o risco de crédito é do emissor, não da instituição onde o título foi comprado.
// CNPJ vazio significa Tesouro Nacional (risco soberano).
type Issuer struct {
	Name string
	CNPJ string
}

func (i Issuer) IsSovereign() bool { return i.CNPJ == "" }

func (i Issuer) Key() string {
	if i.CNPJ == "" {
		return i.Name
	}
	return i.CNPJ
}

// FGCCoveredTypes: depósitos e letras de instituições financeiras. Debêntures, CRI, CRA, fundos, ações e
// Tesouro não têm a garantia.
var FGCCoveredTypes = map[string]bool{"CDB": true, "RDB": true, "LCI": true, "LCA": true, "LC": true}

// Position é uma posição lida de uma instituição. Invested é o custo de aquisição.
type Position struct {
	InstitutionID   shared.InstitutionID
	InvestmentID    string
	Product         Product
	InvestmentType  string // CDB, LCI, DEBENTURE, CRA, TESOURO_SELIC, FIM, ACAO...
	Name            string
	Issuer          Issuer
	Indexer         Indexer
	RateDescription string
	PurchaseDate    time.Time // data (UTC, meia-noite)
	DueDate         *time.Time
	Invested        decimal.Decimal
	Gross           decimal.Decimal
	Net             decimal.Decimal
	IncomeTax       decimal.Decimal
	OtherTaxes      decimal.Decimal
	Blocked         decimal.Decimal
}

// Validate aplica os invariantes do construtor Kotlin.
func (p Position) Validate() error {
	if !p.Invested.IsPositive() {
		return shared.InvalidRequest("Custo de aquisição deve ser positivo")
	}
	if p.Gross.IsNegative() || p.Net.IsNegative() {
		return shared.InvalidRequest("Saldos não podem ser negativos")
	}
	return nil
}

func (p Position) GrossGain() decimal.Decimal   { return p.Gross.Sub(p.Invested) }
func (p Position) NetGain() decimal.Decimal     { return p.Net.Sub(p.Invested) }
func (p Position) GrossReturn() decimal.Decimal { return Ratio(p.GrossGain(), p.Invested) }
func (p Position) Taxes() decimal.Decimal       { return p.IncomeTax.Add(p.OtherTaxes) }

// FGCCovered: só renda fixa bancária dos tipos cobertos.
func (p Position) FGCCovered() bool {
	return p.Product == RendaFixaBancaria && FGCCoveredTypes[p.InvestmentType]
}

// AnnualizedReturn desde a compra, para comparar posições compradas em datas diferentes.
// nil com menos de 30 dias.
func (p Position) AnnualizedReturn(asOf time.Time) *decimal.Decimal {
	days := DaysBetween(p.PurchaseDate, asOf)
	if days < 30 {
		return nil
	}
	factor := p.Gross.InexactFloat64() / p.Invested.InexactFloat64()
	v := decimal.NewFromFloat(math.Pow(factor, 365.0/float64(days)) - 1).RoundBank(4)
	return &v
}

// Ratio é part/total com 4 casas e arredondamento bancário (HALF_EVEN), 0 quando total é 0.
func Ratio(part, total decimal.Decimal) decimal.Decimal {
	if total.IsZero() {
		return decimal.Zero
	}
	return part.DivRound(total, 16).RoundBank(4)
}

// DaysBetween conta dias de calendário entre duas datas (como ChronoUnit.DAYS.between em LocalDate).
func DaysBetween(from, to time.Time) int64 {
	f := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	t := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	return int64(t.Sub(f).Hours() / 24)
}

// Date cria uma data UTC à meia-noite.
func Date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// ParseDate lê yyyy-mm-dd.
func ParseDate(s string) (time.Time, error) { return time.Parse(time.DateOnly, s) }
