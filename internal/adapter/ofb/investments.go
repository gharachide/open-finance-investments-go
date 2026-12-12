package ofb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
)

// MaxParallelCalls limita as posições buscadas ao mesmo tempo por instituição, para não martelar o banco.
const MaxParallelCalls = 6

// InvestmentsGateway lê as cinco APIs: para cada produto permitido, lista todas as páginas e busca detalhe e
// saldo de cada investimento em paralelo (com limite).
type InvestmentsGateway struct {
	C      *Client
	Tokens *ConsentTokens
}

var _ app.InvestmentsGateway = (*InvestmentsGateway)(nil)

func (g *InvestmentsGateway) Positions(ctx context.Context, inst app.Institution, c consent.Consent, products []investment.Product) ([]investment.Position, error) {
	positions, err := g.positions(ctx, inst, c, products)
	var te *TransmitterError
	if errors.As(err, &te) && te.Status == http.StatusUnauthorized {
		// 401 numa API de dados: token invalidado ou consentimento encerrado. O caso de uso confirma via GET /consents.
		return nil, errors.Join(app.ErrConsentRejectedAtTransmitter, err)
	}
	return positions, err
}

type item struct {
	product investment.Product
	summary investmentSummaryDTO
}

func (g *InvestmentsGateway) positions(ctx context.Context, inst app.Institution, c consent.Consent, products []investment.Product) ([]investment.Position, error) {
	token, err := g.Tokens.ForConsent(ctx, inst, c)
	if err != nil {
		return nil, err
	}
	// 1) listas dos produtos em paralelo (no Kotlin eram sequenciais)
	lists := make([][]item, len(products))
	eg, ctx1 := errgroup.WithContext(ctx)
	for i, p := range products {
		eg.Go(func() error {
			items, err := g.list(ctx1, inst, p, token)
			lists[i] = items
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	var all []item
	for _, l := range lists {
		all = append(all, l...)
	}
	// 2) detalhe + saldo de cada investimento, no máximo MaxParallelCalls posições ao mesmo tempo
	out := make([]investment.Position, len(all))
	eg, ctx2 := errgroup.WithContext(ctx)
	eg.SetLimit(MaxParallelCalls)
	for i, it := range all {
		eg.Go(func() error {
			p, err := g.position(ctx2, inst, it, token)
			out[i] = p
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func base(inst app.Institution, p investment.Product) string {
	return inst.APIBaseURL + "/" + p.API() + "/v1/investments"
}

func (g *InvestmentsGateway) list(ctx context.Context, inst app.Institution, p investment.Product, token string) ([]item, error) {
	var all []item
	next := base(inst, p) + "?page=1&page-size=100"
	for pages := 0; next != "" && pages < 1000; pages++ {
		var page envelope[[]investmentSummaryDTO]
		if err := g.C.Exchange(ctx, inst, p.API()+":list", http.MethodGet, next, token, nil, nil, &page); err != nil {
			return nil, err
		}
		for _, s := range page.Data {
			all = append(all, item{p, s})
		}
		next = ""
		if page.Links != nil && len(page.Data) > 0 {
			next = page.Links.Next
		}
	}
	return all, nil
}

func (g *InvestmentsGateway) position(ctx context.Context, inst app.Institution, it item, token string) (investment.Position, error) {
	u := base(inst, it.product) + "/" + url.PathEscape(it.summary.InvestmentID)
	var (
		detail  envelope[investmentDetailDTO]
		balance envelope[investmentBalanceDTO]
		wg      sync.WaitGroup
		e1, e2  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		e1 = g.C.Exchange(ctx, inst, it.product.API()+":get", http.MethodGet, u, token, nil, nil, &detail)
	}()
	go func() {
		defer wg.Done()
		e2 = g.C.Exchange(ctx, inst, it.product.API()+":balances", http.MethodGet, u+"/balances", token, nil, nil, &balance)
	}()
	wg.Wait()
	if err := errors.Join(e1, e2); err != nil {
		return investment.Position{}, err
	}
	return toPosition(inst, it.product, detail.Data, balance.Data)
}

func toPosition(inst app.Institution, p investment.Product, d investmentDetailDTO, b investmentBalanceDTO) (investment.Position, error) {
	var errs []error
	dec := func(field, s string) decimal.Decimal {
		v, err := decimal.NewFromString(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s inválido: %q", field, s))
		}
		return v
	}
	indexer := investment.ParseIndexer(d.Remuneration.Indexer)
	purchase, err := investment.ParseDate(d.PurchaseDate)
	if err != nil {
		errs = append(errs, err)
	}
	pos := investment.Position{
		InstitutionID: inst.ID, InvestmentID: d.InvestmentID, Product: p, InvestmentType: d.InvestmentType,
		Name: d.ProductName, Issuer: investment.Issuer{Name: d.IssuerName, CNPJ: d.IssuerInstitutionCnpjNumber},
		Indexer: indexer, RateDescription: rate(indexer, d), PurchaseDate: purchase,
		Invested:   dec("quantity", b.Quantity).Mul(dec("purchaseUnitPrice", b.PurchaseUnitPrice.Amount)).RoundBank(2),
		Gross:      dec("grossAmount", b.GrossAmount.Amount),
		Net:        dec("netAmount", b.NetAmount.Amount),
		IncomeTax:  dec("incomeTax", b.IncomeTax.Amount),
		OtherTaxes: dec("financialTransactionTax", b.FinancialTransactionTax.Amount),
		Blocked:    dec("blockedBalance", b.BlockedBalance.Amount),
	}
	if d.DueDate != "" {
		due, err := investment.ParseDate(d.DueDate)
		if err != nil {
			errs = append(errs, err)
		}
		pos.DueDate = &due
	}
	if len(errs) > 0 {
		return pos, fmt.Errorf("investimento %s: %w", d.InvestmentID, errors.Join(errs...))
	}
	return pos, pos.Validate()
}

func rate(i investment.Indexer, d investmentDetailDTO) string {
	pct := func(s string) string {
		v, err := decimal.NewFromString(s)
		if err != nil {
			return ""
		}
		return strings.Replace(v.Shift(2).String(), ".", ",", 1) + "%"
	}
	r := d.Remuneration
	switch {
	case i == investment.CDI && r.PostFixedIndexerPercentage != "":
		return pct(r.PostFixedIndexerPercentage) + " do CDI"
	case i == investment.PreFixado && r.PreFixedRate != "":
		return pct(r.PreFixedRate) + " a.a."
	case i == investment.IPCA && r.PreFixedRate != "":
		return "IPCA + " + pct(r.PreFixedRate)
	case i == investment.Selic && r.PreFixedRate != "":
		return "Selic + " + pct(r.PreFixedRate)
	}
	return ""
}
