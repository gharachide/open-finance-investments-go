package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

type SourceStatus string

const (
	SourceOK           SourceStatus = "OK"
	SourceUnavailable  SourceStatus = "UNAVAILABLE"
	SourceConsentEnded SourceStatus = "CONSENT_ENDED"
)

// Source diz de onde veio cada parte da carteira e o que ficou de fora.
type Source struct {
	InstitutionID shared.InstitutionID
	ConsentID     shared.ConsentID
	Products      []investment.Product
	Status        SourceStatus
	Positions     int
	Detail        string
}

type PortfolioResult struct {
	Analysis investment.Analysis
	Sources  []Source
}

// Complete: todas as fontes responderam. Uma carteira parcial esconde risco (o alerta de FGC some).
func (r PortfolioResult) Complete() bool {
	if len(r.Sources) == 0 {
		return false
	}
	for _, s := range r.Sources {
		if s.Status != SourceOK {
			return false
		}
	}
	return true
}

// Outcome classifica o resultado para métricas.
func (r PortfolioResult) Outcome() string {
	switch {
	case len(r.Sources) == 0:
		return "empty"
	case r.Complete():
		return "complete"
	case slices.ContainsFunc(r.Sources, func(s Source) bool { return s.Status == SourceOK }):
		return "partial"
	}
	return "failed"
}

// Portfolio consolida a carteira em todas as instituições onde o usuário autorizou o compartilhamento.
// As instituições são lidas em paralelo (uma goroutine por instituição); uma que falhe não derruba as outras.
type Portfolio struct {
	Ctx     *ConsentContext
	Gateway InvestmentsGateway
	Events  InvestmentEvents
}

func (p *Portfolio) Consolidate(ctx context.Context, owner shared.CPF) (PortfolioResult, error) {
	all, err := p.Ctx.Consents.FindByOwner(ctx, owner)
	if err != nil {
		return PortfolioResult{}, err
	}
	// Um consentimento ativo com alguma permissão de investimentos por instituição (o mais recente).
	latest := map[shared.InstitutionID]consent.Consent{}
	var order []shared.InstitutionID
	for _, original := range all {
		cs, err := p.Ctx.Refreshed(ctx, original)
		if err != nil {
			return PortfolioResult{}, err
		}
		if cs.Status != consent.Authorised || len(investment.ReadableWith(cs.Permissions)) == 0 {
			continue
		}
		cur, seen := latest[cs.InstitutionID]
		if !seen {
			order = append(order, cs.InstitutionID)
		}
		if !seen || cs.CreatedAt.After(cur.CreatedAt) {
			latest[cs.InstitutionID] = cs
		}
	}
	slices.Sort(order) // saída determinística

	type fetched struct {
		source    Source
		positions []investment.Position
	}
	results := make([]fetched, len(order))
	var wg sync.WaitGroup
	for i, inst := range order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, pos := p.fetch(ctx, latest[inst])
			results[i] = fetched{src, pos}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return PortfolioResult{}, err
	}

	var positions []investment.Position
	sources := make([]Source, 0, len(results))
	for _, r := range results {
		positions = append(positions, r.positions...)
		sources = append(sources, r.source)
	}
	res := PortfolioResult{Analysis: investment.Analyze(positions, p.Ctx.Now()), Sources: sources}
	if p.Events != nil {
		p.Events.Consolidated(ctx, res)
	}
	return res, nil
}

func (p *Portfolio) fetch(ctx context.Context, cs consent.Consent) (Source, []investment.Position) {
	products := investment.ReadableWith(cs.Permissions)
	src := Source{InstitutionID: cs.InstitutionID, ConsentID: cs.ID, Products: products}
	inst, err := p.Ctx.Institution(cs.InstitutionID)
	if err == nil {
		var positions []investment.Position
		positions, err = span(ctx, p.Ctx.tracer(), "investments.fetch", map[string]string{"institution": string(cs.InstitutionID)},
			func(ctx context.Context) ([]investment.Position, error) {
				return p.Gateway.Positions(ctx, inst, cs, products)
			})
		if err == nil {
			src.Status, src.Positions = SourceOK, len(positions)
			return src, positions
		}
	}
	if !isRejectedAtTransmitter(err) {
		src.Status, src.Detail = SourceUnavailable, err.Error()
		return src, nil
	}
	// O banco recusou o token: confirma no GET /consents se o compartilhamento acabou lá.
	synced, syncErr := p.Ctx.SyncOne(ctx, cs)
	switch {
	case syncErr != nil:
		// No Kotlin uma falha aqui escapava do catch e derrubava a consolidação inteira; aqui vira fonte indisponível.
		src.Status, src.Detail = SourceUnavailable, fmt.Sprintf("A instituição recusou o acesso e a confirmação falhou: %v", errors.Join(err, syncErr))
	case synced.Status == consent.Authorised:
		src.Status, src.Detail = SourceUnavailable, "A instituição recusou o acesso: "+err.Error()
	default:
		src.Status, src.Detail = SourceConsentEnded, fmt.Sprintf("Consentimento encerrado na instituição (%s)", synced.Rejection.Reason)
	}
	return src, nil
}
