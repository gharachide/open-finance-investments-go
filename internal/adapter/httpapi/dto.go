package httpapi

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
)

// Os DTOs reproduzem o JSON da API Kotlin (inclusive omitindo campos nulos, como o Jackson com non_null),
// para que front-end, scripts/demo.sh e dashboards não percebam a troca.

type institutionResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	CNPJ string `json:"cnpj"`
}

type rejectionResponse struct {
	Reason     string `json:"reason"`
	RejectedBy string `json:"rejectedBy"`
}

type consentResponse struct {
	ID                   string             `json:"id"`
	InstitutionID        string             `json:"institutionId"`
	TransmitterConsentID string             `json:"transmitterConsentId"`
	Status               string             `json:"status"`
	LastEvent            string             `json:"lastEvent,omitempty"`
	Permissions          []string           `json:"permissions"`
	CreatedAt            time.Time          `json:"createdAt"`
	StatusUpdatedAt      time.Time          `json:"statusUpdatedAt"`
	ExpiresAt            time.Time          `json:"expiresAt"`
	Extensions           int                `json:"extensions"`
	Rejection            *rejectionResponse `json:"rejection,omitempty"`
}

func rejection(r *consent.Rejection) *rejectionResponse {
	if r == nil {
		return nil
	}
	return &rejectionResponse{string(r.Reason), string(r.RejectedBy)}
}

func consentOf(c consent.Consent) consentResponse {
	r := consentResponse{
		ID: c.ID.String(), InstitutionID: string(c.InstitutionID), TransmitterConsentID: c.ExternalID, Status: string(c.Status),
		Permissions: c.Permissions.Strings(), CreatedAt: c.CreatedAt, StatusUpdatedAt: c.StatusUpdatedAt, ExpiresAt: c.ExpiresAt,
		Extensions: c.Extensions(), Rejection: rejection(c.Rejection),
	}
	if t := c.LastTransition(); t != nil {
		r.LastEvent = string(t.Event)
	}
	return r
}

type transitionResponse struct {
	Sequence    int                `json:"sequence"`
	Event       string             `json:"event"`
	Description string             `json:"description"`
	From        string             `json:"from,omitempty"`
	To          string             `json:"to"`
	At          time.Time          `json:"at"`
	Rejection   *rejectionResponse `json:"rejection,omitempty"`
	ExpiresAt   *time.Time         `json:"expiresAt,omitempty"`
}

func transitionOf(t consent.Transition) transitionResponse {
	return transitionResponse{t.Sequence, string(t.Event), t.Event.Description(), string(t.From), string(t.To), t.At, rejection(t.Rejection), t.ExpiresAt}
}

type createConsentRequest struct {
	InstitutionID      string     `json:"institutionId"`
	DataGroups         []string   `json:"dataGroups"`
	ExpirationDateTime *time.Time `json:"expirationDateTime"`
}

type extendConsentRequest struct {
	ExpirationDateTime time.Time `json:"expirationDateTime"`
}

type consentCreatedResponse struct {
	Consent          consentResponse `json:"consent"`
	AuthorizationURL string          `json:"authorizationUrl"`
}

// ---------- carteira ----------

type sliceResponse struct {
	Key    string          `json:"key"`
	Label  string          `json:"label"`
	Amount decimal.Decimal `json:"amount"`
	Share  decimal.Decimal `json:"share"`
}

type positionResponse struct {
	InstitutionID    string           `json:"institutionId"`
	InvestmentID     string           `json:"investmentId"`
	Product          string           `json:"product"`
	InvestmentType   string           `json:"investmentType"`
	Name             string           `json:"name"`
	Issuer           string           `json:"issuer"`
	IssuerCNPJ       string           `json:"issuerCnpj,omitempty"`
	Rate             string           `json:"rate,omitempty"`
	PurchaseDate     string           `json:"purchaseDate"`
	DueDate          string           `json:"dueDate,omitempty"`
	Invested         decimal.Decimal  `json:"invested"`
	Gross            decimal.Decimal  `json:"gross"`
	Net              decimal.Decimal  `json:"net"`
	Taxes            decimal.Decimal  `json:"taxes"`
	GrossReturn      decimal.Decimal  `json:"grossReturn"`
	AnnualizedReturn *decimal.Decimal `json:"annualizedReturn,omitempty"`
	FGCCovered       bool             `json:"fgcCovered"`
	Liquidity        string           `json:"liquidity"`
}

type alertResponse struct {
	Kind      string           `json:"kind"`
	Severity  string           `json:"severity"`
	Message   string           `json:"message"`
	Issuer    string           `json:"issuer,omitempty"`
	Amount    *decimal.Decimal `json:"amount,omitempty"`
	Positions []string         `json:"positions"`
}

type moveResponse struct {
	Product      string          `json:"product"`
	Label        string          `json:"label"`
	CurrentShare decimal.Decimal `json:"currentShare"`
	TargetShare  decimal.Decimal `json:"targetShare"`
	Amount       decimal.Decimal `json:"amount"`
}

type rebalancingResponse struct {
	Profile        string          `json:"profile"`
	Moves          []moveResponse  `json:"moves"`
	FGCAdjustments []alertResponse `json:"fgcAdjustments"`
	Disclaimer     string          `json:"disclaimer"`
}

type sourceResponse struct {
	InstitutionID string   `json:"institutionId"`
	ConsentID     string   `json:"consentId"`
	Products      []string `json:"products"`
	Status        string   `json:"status"`
	Positions     int      `json:"positions"`
	Detail        string   `json:"detail,omitempty"`
}

type totals struct {
	Invested    decimal.Decimal `json:"invested"`
	Gross       decimal.Decimal `json:"gross"`
	Net         decimal.Decimal `json:"net"`
	Taxes       decimal.Decimal `json:"taxes"`
	GrossReturn decimal.Decimal `json:"grossReturn"`
	NetReturn   decimal.Decimal `json:"netReturn"`
}

type portfolioResponse struct {
	AsOf          string               `json:"asOf"`
	Complete      bool                 `json:"complete"`
	Totals        totals               `json:"totals"`
	ByProduct     []sliceResponse      `json:"byProduct"`
	ByInstitution []sliceResponse      `json:"byInstitution"`
	ByIssuer      []sliceResponse      `json:"byIssuer"`
	ByIndexer     []sliceResponse      `json:"byIndexer"`
	ByLiquidity   []sliceResponse      `json:"byLiquidity"`
	Alerts        []alertResponse      `json:"alerts"`
	Rebalancing   *rebalancingResponse `json:"rebalancing,omitempty"`
	Positions     []positionResponse   `json:"positions"`
	Sources       []sourceResponse     `json:"sources"`
}

const disclaimer = "Simulação educacional com uma alocação-alvo genérica por perfil. Não é recomendação de investimento."

func slicesOf(in []investment.Slice) []sliceResponse {
	out := make([]sliceResponse, len(in))
	for i, s := range in {
		out[i] = sliceResponse{s.Key, s.Label, s.Amount, s.Share}
	}
	return out
}

func alertsOf(in []investment.Alert) []alertResponse {
	out := make([]alertResponse, len(in))
	for i, a := range in {
		r := alertResponse{Kind: string(a.Kind), Severity: string(a.Kind.Severity()), Message: a.Message, Amount: a.Amount, Positions: a.Positions}
		if a.Issuer != nil {
			r.Issuer = a.Issuer.Name
		}
		out[i] = r
	}
	return out
}

func portfolioOf(res app.PortfolioResult, profile *investment.Profile) portfolioResponse {
	a := res.Analysis
	out := portfolioResponse{
		AsOf: a.AsOf.Format(time.DateOnly), Complete: res.Complete(),
		Totals:    totals{a.Invested, a.Gross, a.Net, a.Taxes, a.GrossReturn, a.NetReturn},
		ByProduct: slicesOf(a.ByProduct), ByInstitution: slicesOf(a.ByInstitution), ByIssuer: slicesOf(a.ByIssuer),
		ByIndexer: slicesOf(a.ByIndexer), ByLiquidity: slicesOf(a.ByLiquidity), Alerts: alertsOf(a.Alerts),
		Positions: []positionResponse{}, Sources: []sourceResponse{},
	}
	if profile != nil {
		plan := a.Rebalance(*profile)
		rb := &rebalancingResponse{Profile: string(plan.Profile), Moves: []moveResponse{}, FGCAdjustments: alertsOf(plan.FGCAdjustments), Disclaimer: disclaimer}
		for _, m := range plan.Moves {
			rb.Moves = append(rb.Moves, moveResponse{string(m.Product), m.Product.Label(), m.CurrentShare, m.TargetShare, m.Amount})
		}
		out.Rebalancing = rb
	}
	positions := append([]investment.Position(nil), a.Positions...)
	sortByGrossDesc(positions)
	for _, p := range positions {
		r := positionResponse{
			InstitutionID: string(p.InstitutionID), InvestmentID: p.InvestmentID, Product: string(p.Product), InvestmentType: p.InvestmentType,
			Name: p.Name, Issuer: p.Issuer.Name, IssuerCNPJ: p.Issuer.CNPJ, Rate: p.RateDescription, PurchaseDate: p.PurchaseDate.Format(time.DateOnly),
			Invested: p.Invested, Gross: p.Gross, Net: p.Net, Taxes: p.Taxes(), GrossReturn: p.GrossReturn(),
			AnnualizedReturn: p.AnnualizedReturn(a.AsOf), FGCCovered: p.FGCCovered(), Liquidity: string(a.LiquidityOf(p)),
		}
		if p.DueDate != nil {
			r.DueDate = p.DueDate.Format(time.DateOnly)
		}
		out.Positions = append(out.Positions, r)
	}
	for _, s := range res.Sources {
		prods := make([]string, len(s.Products))
		for i, p := range s.Products {
			prods[i] = string(p)
		}
		out.Sources = append(out.Sources, sourceResponse{string(s.InstitutionID), s.ConsentID.String(), prods, string(s.Status), s.Positions, s.Detail})
	}
	return out
}
