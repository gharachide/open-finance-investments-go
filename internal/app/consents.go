package app

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// ConsentContext reúne as dependências comuns. Toda gravação passa por Persist, que salva o agregado e
// publica um evento para cada transição nova: é impossível mudar o estado sem que métrica e auditoria saibam.
type ConsentContext struct {
	Directory InstitutionDirectory
	Gateway   ConsentGateway
	Consents  ConsentRepository
	Sessions  SessionRepository
	Vault     TokenVault
	Events    ConsentEvents
	Clock     func() time.Time
	Tracer    Tracer
}

func (c *ConsentContext) Now() time.Time { return c.Clock().UTC() }

func (c *ConsentContext) tracer() Tracer {
	if c.Tracer == nil {
		return NoopTracer
	}
	return c.Tracer
}

func (c *ConsentContext) Institution(id shared.InstitutionID) (Institution, error) {
	inst, ok := c.Directory.Find(id)
	if !ok {
		return Institution{}, shared.NotFound("Instituição %s não encontrada no Diretório", id)
	}
	return inst, nil
}

// Owned devolve o consentimento do dono. Mesmo erro para "não existe" e "é de outra pessoa",
// para não vazar a existência do recurso.
func (c *ConsentContext) Owned(ctx context.Context, id shared.ConsentID, owner shared.CPF) (consent.Consent, error) {
	found, err := c.Consents.FindByID(ctx, id)
	if err != nil {
		return consent.Consent{}, err
	}
	if found == nil || found.Owner != owner {
		return consent.Consent{}, shared.NotFound("Consentimento %s não encontrado", id)
	}
	return *found, nil
}

// Persist grava e publica as transições que before ainda não tinha. before nil = consentimento novo.
func (c *ConsentContext) Persist(ctx context.Context, before *consent.Consent, after consent.Consent) (consent.Consent, error) {
	known := 0
	if before != nil {
		known = len(before.History)
		if known == len(after.History) {
			return after, nil // nada mudou
		}
	}
	if err := c.Consents.Save(ctx, after); err != nil {
		return after, err
	}
	for _, t := range after.History[known:] {
		c.Events.Transitioned(ctx, after, t)
	}
	if after.Status == consent.Rejected {
		if err := c.Vault.Delete(ctx, after.ID); err != nil {
			return after, err
		}
	}
	return after, nil
}

// Refreshed aplica a expiração (se venceu) e persiste antes de qualquer outra regra.
func (c *ConsentContext) Refreshed(ctx context.Context, cs consent.Consent) (consent.Consent, error) {
	next, changed := cs.ExpireIfNeeded(c.Now())
	if !changed {
		return cs, nil
	}
	return c.Persist(ctx, &cs, next)
}

// ---------- Casos de uso ----------

type RequestConsentCommand struct {
	Owner         shared.CPF
	InstitutionID shared.InstitutionID
	DataGroups    []consent.DataGroup
	ExpiresAt     time.Time
}

type RequestConsentResult struct {
	Consent          consent.Consent
	AuthorizationURL *url.URL
}

// RequestConsent é o passo 1: cria na transmissora e devolve para onde redirecionar o usuário.
func (c *ConsentContext) RequestConsent(ctx context.Context, cmd RequestConsentCommand) (RequestConsentResult, error) {
	now := c.Now()
	inst, err := c.Institution(cmd.InstitutionID)
	if err != nil {
		return RequestConsentResult{}, err
	}
	perms, err := consent.PermissionsFor(cmd.DataGroups)
	if err != nil {
		return RequestConsentResult{}, shared.InvalidRequest("%s", err.Error())
	}
	if err := consent.ValidateExpiration(cmd.ExpiresAt, now); err != nil {
		return RequestConsentResult{}, err
	}
	remote, err := span(ctx, c.tracer(), "consent.create", map[string]string{"institution": string(inst.ID)},
		func(ctx context.Context) (RemoteConsent, error) {
			return c.Gateway.CreateConsent(ctx, inst, ConsentCreation{cmd.Owner, perms, cmd.ExpiresAt})
		})
	if err != nil {
		return RequestConsentResult{}, err
	}
	created, err := consent.Requested(cmd.Owner, inst.ID, remote.ExternalID, remote.Permissions, cmd.ExpiresAt, now, shared.NewConsentID())
	if err != nil {
		return RequestConsentResult{}, err
	}
	if _, err := c.Persist(ctx, nil, created); err != nil {
		return RequestConsentResult{}, err
	}
	session := auth.StartSession(created.ID, inst.ID, now)
	if err := c.Sessions.Save(ctx, session); err != nil {
		return RequestConsentResult{}, err
	}
	u, err := span(ctx, c.tracer(), "fapi.par", nil, func(ctx context.Context) (*url.URL, error) {
		return c.Gateway.AuthorizationURL(ctx, inst, created, session)
	})
	if err != nil {
		return RequestConsentResult{}, err
	}
	return RequestConsentResult{created, u}, nil
}

type CompleteAuthorizationCommand struct {
	State string
	Code  string // vazio = usuário recusou
	Error string
	// Issuer é o parâmetro iss da resposta (RFC 9207), contra ataques de mix-up.
	Issuer string
}

// CompleteAuthorization é o passo 2: o usuário volta da transmissora com code (aprovou) ou error (recusou).
func (c *ConsentContext) CompleteAuthorization(ctx context.Context, cmd CompleteAuthorizationCommand) (consent.Consent, error) {
	session, err := c.Sessions.Consume(ctx, cmd.State)
	if err != nil {
		return consent.Consent{}, err
	}
	if session == nil {
		return consent.Consent{}, shared.InvalidAuthorization("state desconhecido ou já utilizado")
	}
	if session.IsExpired(c.Now()) {
		return consent.Consent{}, shared.InvalidAuthorization("A sessão de autorização expirou")
	}
	found, err := c.Consents.FindByID(ctx, session.ConsentID)
	if err != nil {
		return consent.Consent{}, err
	}
	if found == nil {
		return consent.Consent{}, shared.NotFound("Consentimento não encontrado")
	}
	cs, err := c.Refreshed(ctx, *found)
	if err != nil {
		return cs, err
	}
	inst, err := c.Institution(session.InstitutionID)
	if err != nil {
		return cs, err
	}
	if cmd.Issuer != "" && cmd.Issuer != inst.Issuer {
		return cs, shared.InvalidAuthorization("iss da resposta não corresponde à instituição da jornada")
	}
	if cmd.Code == "" {
		next, err := cs.RejectByUser(c.Now())
		if err != nil {
			return cs, err
		}
		return c.Persist(ctx, &cs, next)
	}
	tokens, err := span(ctx, c.tracer(), "fapi.token-exchange", nil, func(ctx context.Context) (auth.TokenSet, error) {
		return c.Gateway.ExchangeCode(ctx, inst, cmd.Code, *session)
	})
	if err != nil {
		return cs, err
	}
	remote, err := span(ctx, c.tracer(), "consent.check", nil, func(ctx context.Context) (RemoteConsent, error) {
		return c.Gateway.FetchConsent(ctx, inst, cs.ExternalID)
	})
	if err != nil {
		return cs, err
	}
	if remote.Status != consent.Authorised {
		reason := consent.ConsentTechnicalIssue
		if remote.Rejection != nil {
			reason = remote.Rejection.Reason
		}
		return c.Persist(ctx, &cs, cs.RejectByTransmitter(reason, c.Now()))
	}
	authorised, err := cs.Authorise(c.Now())
	if err != nil {
		return cs, err
	}
	if err := c.Vault.Store(ctx, authorised.ID, tokens); err != nil {
		return cs, err
	}
	return c.Persist(ctx, &cs, authorised)
}

// RevokeConsent: valida as regras antes de chamar o banco.
func (c *ConsentContext) RevokeConsent(ctx context.Context, owner shared.CPF, id shared.ConsentID) (consent.Consent, error) {
	cs, err := c.ownedRefreshed(ctx, id, owner)
	if err != nil {
		return cs, err
	}
	revoked, err := cs.Revoke(c.Now())
	if err != nil {
		return cs, err
	}
	inst, err := c.Institution(cs.InstitutionID)
	if err != nil {
		return cs, err
	}
	if err := c.Gateway.RevokeConsent(ctx, inst, cs.ExternalID); err != nil {
		return cs, err
	}
	return c.Persist(ctx, &cs, revoked)
}

// ExtendConsent estende a validade sem nova jornada de redirecionamento.
func (c *ConsentContext) ExtendConsent(ctx context.Context, owner shared.CPF, id shared.ConsentID, newExpiration time.Time, cust CustomerContext) (consent.Consent, error) {
	cs, err := c.ownedRefreshed(ctx, id, owner)
	if err != nil {
		return cs, err
	}
	extended, err := cs.Extend(newExpiration, c.Now()) // valida antes de chamar o banco
	if err != nil {
		return cs, err
	}
	inst, err := c.Institution(cs.InstitutionID)
	if err != nil {
		return cs, err
	}
	if _, err := span(ctx, c.tracer(), "consent.extend", nil, func(ctx context.Context) (RemoteConsent, error) {
		return c.Gateway.ExtendConsent(ctx, inst, cs, newExpiration, cust)
	}); err != nil {
		return cs, err
	}
	return c.Persist(ctx, &cs, extended)
}

// SyncResult resume uma rodada do job de ciclo de vida.
type SyncResult struct{ Checked, Changed, Failed int }

// SyncConsents aplica expirações e sincroniza com a transmissora, detectando revogações feitas fora do OFCI.
func (c *ConsentContext) SyncConsents(ctx context.Context, batch int) (SyncResult, error) {
	open, err := c.Consents.FindOpen(ctx, batch)
	if err != nil {
		return SyncResult{}, err
	}
	res := SyncResult{Checked: len(open)}
	for _, original := range open {
		cs, err := c.Refreshed(ctx, original)
		if err != nil {
			res.Failed++
			continue
		}
		if len(cs.History) != len(original.History) {
			res.Changed++
		}
		if cs.Status != consent.Authorised {
			continue
		}
		synced, err := c.SyncOne(ctx, cs)
		switch {
		case err != nil:
			res.Failed++
		case len(synced.History) != len(cs.History):
			res.Changed++
		}
	}
	// limpeza das jornadas abandonadas (6× o TTL, como no Kotlin)
	_, _ = c.Sessions.DeleteOlderThan(ctx, c.Now().Add(-6*auth.SessionTTL))
	return res, nil
}

// SyncOne consulta GET /consents/{id} e aplica o resultado.
func (c *ConsentContext) SyncOne(ctx context.Context, cs consent.Consent) (consent.Consent, error) {
	inst, err := c.Institution(cs.InstitutionID)
	if err != nil {
		return cs, err
	}
	remote, err := span(ctx, c.tracer(), "consent.sync", map[string]string{"institution": string(cs.InstitutionID)},
		func(ctx context.Context) (RemoteConsent, error) {
			return c.Gateway.FetchConsent(ctx, inst, cs.ExternalID)
		})
	if err != nil {
		return cs, err
	}
	return c.Persist(ctx, &cs, cs.SyncWithTransmitter(remote.Status, remote.Rejection, c.Now()))
}

// ListConsents devolve os consentimentos do dono, do mais recente para o mais antigo.
func (c *ConsentContext) ListConsents(ctx context.Context, owner shared.CPF) ([]consent.Consent, error) {
	all, err := c.Consents.FindByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]consent.Consent, 0, len(all))
	for _, cs := range all {
		r, err := c.Refreshed(ctx, cs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b consent.Consent) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (c *ConsentContext) GetConsent(ctx context.Context, owner shared.CPF, id shared.ConsentID) (consent.Consent, error) {
	return c.ownedRefreshed(ctx, id, owner)
}

func (c *ConsentContext) ownedRefreshed(ctx context.Context, id shared.ConsentID, owner shared.CPF) (consent.Consent, error) {
	cs, err := c.Owned(ctx, id, owner)
	if err != nil {
		return cs, err
	}
	return c.Refreshed(ctx, cs)
}

// isRejectedAtTransmitter facilita o errors.Is em adaptadores que embrulham o erro.
func isRejectedAtTransmitter(err error) bool { return errors.Is(err, ErrConsentRejectedAtTransmitter) }
