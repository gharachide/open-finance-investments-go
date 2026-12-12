package mock

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// Premissas da simulação (a.a.). Não são cotações reais.
const (
	cdiRate   = 0.1115
	selicRate = 0.1125
	ipcaRate  = 0.046
)

type product struct{ api, permission string }

var products = map[string]product{
	"bank-fixed-incomes":   {"bank-fixed-incomes", "BANK_FIXED_INCOMES_READ"},
	"credit-fixed-incomes": {"credit-fixed-incomes", "CREDIT_FIXED_INCOMES_READ"},
	"treasure-titles":      {"treasure-titles", "TREASURE_TITLES_READ"},
	"funds":                {"funds", "FUNDS_READ"},
	"variable-incomes":     {"variable-incomes", "VARIABLE_INCOMES_READ"},
}

// holding é uma posição do banco simulado. Emissores, fundos e tickers são fictícios.
type holding struct {
	key, api, investmentType, name, issuerName, issuerCNPJ, indexer string
	rate                                                            string // % do CDI, taxa pré ou spread; "" se não se aplica
	purchase, due                                                   string
	quantity, unitPrice                                             string
	fundAnnualReturn                                                float64
	closingPrice                                                    string
}

const (
	bancoC     = "Banco C S.A."
	bancoCCNPJ = "44555666000164"
)

// portfolios é a carteira de exemplo, a mesma para qualquer CPF. A história: o investidor comprou CDB do mesmo
// emissor (Banco C) pelo Banco A e pela plataforma do Banco B. Cada banco vê menos de R$ 250 mil; somado, passa do FGC.
var portfolios = map[string][]holding{
	"banco-a": {
		{key: "cdb-a", api: "bank-fixed-incomes", investmentType: "CDB", name: "CDB Banco A 105% CDI", issuerName: "Banco A S.A.", issuerCNPJ: "11222333000181", indexer: "CDI", rate: "1.05", purchase: "2025-03-10", due: "2027-03-10", quantity: "60", unitPrice: "1000"},
		{key: "cdb-c", api: "bank-fixed-incomes", investmentType: "CDB", name: "CDB Banco C 120% CDI", issuerName: bancoC, issuerCNPJ: bancoCCNPJ, indexer: "CDI", rate: "1.20", purchase: "2025-06-02", due: "2028-06-02", quantity: "150", unitPrice: "1000"},
		{key: "lci-a", api: "bank-fixed-incomes", investmentType: "LCI", name: "LCI Banco A 92% CDI", issuerName: "Banco A S.A.", issuerCNPJ: "11222333000181", indexer: "CDI", rate: "0.92", purchase: "2026-01-15", due: "2026-12-20", quantity: "40", unitPrice: "1000"},
		{key: "tesouro-selic", api: "treasure-titles", investmentType: "TESOURO_SELIC", name: "Tesouro Selic 2029", issuerName: "Tesouro Nacional", indexer: "SELIC", rate: "0.0005", purchase: "2024-08-01", due: "2029-03-01", quantity: "3.5", unitPrice: "14285.71"},
		{key: "fundo-credito", api: "funds", investmentType: "FIM", name: "Fundo A Crédito Privado FIC FIM", issuerName: "Gestora A", issuerCNPJ: "55666777000155", indexer: "NAO_SE_APLICA", purchase: "2025-09-01", quantity: "2500", unitPrice: "12", fundAnnualReturn: 0.118},
	},
	"banco-b": {
		{key: "cdb-c-pre", api: "bank-fixed-incomes", investmentType: "CDB", name: "CDB Banco C 13,2% a.a.", issuerName: bancoC, issuerCNPJ: bancoCCNPJ, indexer: "PRE_FIXADO", rate: "0.132", purchase: "2026-02-20", due: "2029-02-20", quantity: "110", unitPrice: "1000"},
		{key: "debenture-d", api: "credit-fixed-incomes", investmentType: "DEBENTURE", name: "Debênture Empresa D IPCA+6,8%", issuerName: "Empresa D S.A.", issuerCNPJ: "66777888000146", indexer: "IPCA", rate: "0.068", purchase: "2025-11-05", due: "2031-11-05", quantity: "45", unitPrice: "1000"},
		{key: "cra-e", api: "credit-fixed-incomes", investmentType: "CRA", name: "CRA Securitizadora E IPCA+7,1%", issuerName: "Securitizadora E S.A.", issuerCNPJ: "77888999000137", indexer: "IPCA", rate: "0.071", purchase: "2026-04-10", due: "2030-04-10", quantity: "25", unitPrice: "1000"},
		{key: "tesouro-ipca", api: "treasure-titles", investmentType: "TESOURO_IPCA", name: "Tesouro IPCA+ 2035", issuerName: "Tesouro Nacional", indexer: "IPCA", rate: "0.0712", purchase: "2025-05-12", due: "2035-05-15", quantity: "10", unitPrice: "3500"},
		{key: "acao-d", api: "variable-incomes", investmentType: "ACAO", name: "EMPRD3 (Empresa D ON)", issuerName: "Empresa D S.A.", issuerCNPJ: "66777888000146", indexer: "NAO_SE_APLICA", purchase: "2025-07-14", quantity: "800", unitPrice: "18.90", closingPrice: "22.40"},
		{key: "acao-c", api: "variable-incomes", investmentType: "ACAO", name: "BANCC4 (Banco C PN)", issuerName: bancoC, issuerCNPJ: bancoCCNPJ, indexer: "NAO_SE_APLICA", purchase: "2025-10-01", quantity: "1500", unitPrice: "11.30", closingPrice: "9.80"},
		{key: "fundo-acoes", api: "funds", investmentType: "FIA", name: "Fundo B Ações FIA", issuerName: "Gestora B", issuerCNPJ: "88999000000128", indexer: "NAO_SE_APLICA", purchase: "2025-12-01", quantity: "10000", unitPrice: "2", fundAnnualReturn: 0.064},
	},
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func (h holding) invested() decimal.Decimal {
	return dec(h.quantity).Mul(dec(h.unitPrice)).RoundBank(2)
}

type valuation struct {
	gross, net, incomeTax, iof, unitPrice decimal.Decimal
	reference                             string
}

// value calcula o saldo do dia com as premissas da simulação: IR pela tabela regressiva (LCI, LCA, CRI, CRA isentos;
// ação só paga na venda; FIA 15%) e IOF regressivo nos primeiros 30 dias.
func (s *Server) value(h holding) valuation {
	today := s.now()
	purchase, _ := time.Parse(time.DateOnly, h.purchase)
	days := max(0, int64(today.Sub(purchase).Hours()/24))
	years := float64(days) / 365.0
	var gross decimal.Decimal
	switch h.api {
	case "variable-incomes":
		gross = dec(h.quantity).Mul(dec(h.closingPrice))
	case "funds":
		gross = h.invested().Mul(decimal.NewFromFloat(math.Pow(1+h.fundAnnualReturn, years)))
	default:
		gross = h.invested().Mul(decimal.NewFromFloat(math.Pow(1+annualRate(h), years)))
	}
	gross = gross.RoundBank(2)
	gain := decimal.Max(gross.Sub(h.invested()), decimal.Zero)
	iof := gain.Mul(iofRate(days)).RoundBank(2)
	ir := gain.Sub(iof).Mul(incomeTaxRate(h.investmentType, days)).RoundBank(2)
	return valuation{gross: gross, net: gross.Sub(ir).Sub(iof), incomeTax: ir, iof: iof,
		unitPrice: gross.DivRound(dec(h.quantity), 8), reference: today.Format(time.DateOnly)}
}

func annualRate(h holding) float64 {
	r, _ := strconv.ParseFloat(h.rate, 64)
	switch h.indexer {
	case "CDI":
		return cdiRate * r
	case "SELIC":
		return selicRate + r
	case "IPCA":
		return (1+ipcaRate)*(1+r) - 1
	case "PRE_FIXADO":
		return r
	}
	return 0
}

func incomeTaxRate(typ string, days int64) decimal.Decimal {
	switch {
	case typ == "LCI" || typ == "LCA" || typ == "CRI" || typ == "CRA" || typ == "ACAO":
		return decimal.Zero
	case typ == "FIA":
		return dec("0.15")
	case days <= 180:
		return dec("0.225")
	case days <= 360:
		return dec("0.20")
	case days <= 720:
		return dec("0.175")
	}
	return dec("0.15")
}

func iofRate(days int64) decimal.Decimal {
	if days >= 30 {
		return decimal.Zero
	}
	return decimal.NewFromInt(30-days).DivRound(decimal.NewFromInt(30), 4)
}

func (s *Server) investmentID(bank, cpf string, h holding) string {
	return nameUUID(bank + ":" + cpf + ":" + h.key)
}

// authorizeInvestments exige o token do consentimento, vinculado ao certificado, com a permissão E o escopo do produto.
func (s *Server) authorizeInvestments(r *http.Request) (Bank, product, mockConsent, *ofbError) {
	b, e := s.bank(r)
	if e != nil {
		return b, product{}, mockConsent{}, e
	}
	p, ok := products[r.PathValue("api")]
	if !ok {
		return b, p, mockConsent{}, fail(http.StatusNotFound, "NOT_FOUND", "API "+r.PathValue("api")+" não existe")
	}
	c, e := s.requireConsent(b.ID, r, p.permission, p.api)
	if e != nil {
		return b, p, c, e
	}
	s.mu.Lock()
	down := s.unavailable[b.ID]
	s.mu.Unlock()
	if down {
		return b, p, c, fail(http.StatusServiceUnavailable, "SERVICO_INDISPONIVEL", "API de investimentos indisponível")
	}
	return b, p, c, nil
}

func (s *Server) investmentsBase(bank, api string) string {
	return s.mtls(bank) + "/open-banking/" + api + "/v1/investments"
}

func (s *Server) listInvestments(w http.ResponseWriter, r *http.Request) {
	b, p, c, e := s.authorizeInvestments(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	type summary struct {
		BrandName      string `json:"brandName"`
		CompanyCnpj    string `json:"companyCnpj"`
		InvestmentType string `json:"investmentType"`
		InvestmentID   string `json:"investmentId"`
	}
	var items []summary
	for _, h := range portfolios[b.ID] {
		if h.api == p.api {
			items = append(items, summary{b.Name, b.CNPJ, h.investmentType, s.investmentID(b.ID, c.CPF, h)})
		}
	}
	page, _ := strconv.Atoi(cmpOr(r.URL.Query().Get("page"), "1"))
	size, _ := strconv.Atoi(cmpOr(r.URL.Query().Get("page-size"), "25"))
	env, e := paged(s, items, s.investmentsBase(b.ID, p.api), page, size)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

func (s *Server) holding(r *http.Request) (Bank, product, holding, *ofbError) {
	b, p, c, e := s.authorizeInvestments(r)
	if e != nil {
		return b, p, holding{}, e
	}
	for _, h := range portfolios[b.ID] {
		if h.api == p.api && s.investmentID(b.ID, c.CPF, h) == r.PathValue("id") {
			return b, p, h, nil
		}
	}
	return b, p, holding{}, fail(http.StatusNotFound, "NOT_FOUND", "Investimento "+r.PathValue("id")+" não encontrado")
}

func rate4(s string) string { return dec(s).StringFixedBank(4) }

func (s *Server) investmentDetail(w http.ResponseWriter, r *http.Request) {
	b, p, h, e := s.holding(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	rem := map[string]string{"indexer": h.indexer}
	if h.rate != "" {
		switch h.indexer {
		case "CDI":
			rem["postFixedIndexerPercentage"] = rate4(h.rate)
		case "PRE_FIXADO", "IPCA", "SELIC":
			rem["preFixedRate"] = rate4(h.rate)
		}
	}
	d := map[string]any{
		"investmentId": r.PathValue("id"), "investmentType": h.investmentType, "productName": h.name,
		"issuerName": h.issuerName, "remuneration": rem, "purchaseDate": h.purchase,
	}
	if h.issuerCNPJ != "" {
		d["issuerInstitutionCnpjNumber"] = h.issuerCNPJ
	}
	if h.due != "" {
		d["dueDate"] = h.due
	}
	writeJSON(w, http.StatusOK, s.single(d, s.investmentsBase(b.ID, p.api)+"/"+r.PathValue("id")))
}

func (s *Server) investmentBalances(w http.ResponseWriter, r *http.Request) {
	b, p, h, e := s.holding(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	v := s.value(h)
	amt := func(d decimal.Decimal) map[string]string {
		return map[string]string{"amount": d.StringFixedBank(2), "currency": "BRL"}
	}
	writeJSON(w, http.StatusOK, s.single(map[string]any{
		"referenceDate": v.reference, "quantity": dec(h.quantity).String(), "purchaseUnitPrice": amt(dec(h.unitPrice)),
		"updatedUnitPrice": map[string]string{"amount": v.unitPrice.String(), "currency": "BRL"},
		"grossAmount":      amt(v.gross), "netAmount": amt(v.net), "incomeTax": amt(v.incomeTax),
		"financialTransactionTax": amt(v.iof), "blockedBalance": amt(decimal.Zero),
	}, s.investmentsBase(b.ID, p.api)+"/"+r.PathValue("id")+"/balances"))
}
