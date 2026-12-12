package consent

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

var now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

func fixture(t *testing.T, groups ...DataGroup) Consent {
	t.Helper()
	if len(groups) == 0 {
		groups = []DataGroup{GroupContas, GroupCartaoDeCredito}
	}
	perms, err := PermissionsFor(groups)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Requested(shared.MustCPF("529.982.247-25"), "banco-a", "urn:bancoa:1", perms, now.Add(90*24*time.Hour), now, shared.NewConsentID())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func must(t *testing.T) func(Consent, error) Consent {
	return func(c Consent, err error) Consent {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
}

func TestPermissoesSempreComResourcesRead(t *testing.T) {
	p, _ := PermissionsFor([]DataGroup{GroupContas})
	if !p.Has(ResourcesRead) || !p.Has(AccountsRead) || p.Has(CreditCardsAccountsRead) {
		t.Fatalf("%v", p)
	}
	if _, err := PermissionsFor(nil); err == nil {
		t.Fatal("exige ao menos um agrupamento")
	}
}

// Tabela completa da máquina de estados, como no ConsentTest.kt: se alguém mudar uma regra, este teste diz qual.
func TestTabelaDeTransicoes(t *testing.T) {
	later := now.Add(time.Minute)
	start := map[Status]func(*testing.T) Consent{
		AwaitingAuthorisation: func(t *testing.T) Consent { return fixture(t) },
		Authorised: func(t *testing.T) Consent {
			c, err := fixture(t).Authorise(now.Add(30 * time.Second))
			return must(t)(c, err)
		},
		Rejected: func(t *testing.T) Consent {
			c, err := fixture(t).RejectByUser(now.Add(30 * time.Second))
			return must(t)(c, err)
		},
	}
	act := func(c Consent, action string) (Consent, error) {
		switch action {
		case "authorise":
			return c.Authorise(later)
		case "rejectByUser":
			return c.RejectByUser(later)
		case "revoke":
			return c.Revoke(later)
		case "extend":
			return c.Extend(c.ExpiresAt.Add(30*24*time.Hour), later)
		case "revokedAtBank":
			next := c.SyncWithTransmitter(Rejected, &Rejection{CustomerManuallyRevoked, ByUser}, later)
			if len(next.History) == len(c.History) {
				return c, shared.InvalidState("sem mudança")
			}
			return next, nil
		}
		panic(action)
	}
	valid := []struct {
		from   Status
		action string
		to     Status
		event  Event
		rej    *Rejection
	}{
		{AwaitingAuthorisation, "authorise", Authorised, EventAuthorised, nil},
		{AwaitingAuthorisation, "rejectByUser", Rejected, EventRejectedByUser, &Rejection{CustomerManuallyRejected, ByUser}},
		{AwaitingAuthorisation, "revoke", Rejected, EventRejectedByUser, &Rejection{CustomerManuallyRejected, ByUser}},
		{AwaitingAuthorisation, "revokedAtBank", Rejected, EventRevokedAtTransmitter, &Rejection{CustomerManuallyRevoked, ByUser}},
		{Authorised, "revoke", Rejected, EventRevokedByUser, &Rejection{CustomerManuallyRevoked, ByUser}},
		{Authorised, "extend", Authorised, EventExtended, nil},
		{Authorised, "revokedAtBank", Rejected, EventRevokedAtTransmitter, &Rejection{CustomerManuallyRevoked, ByUser}},
	}
	for _, tc := range valid {
		t.Run(fmt.Sprintf("%s+%s->%s", tc.from, tc.action, tc.to), func(t *testing.T) {
			c, err := act(start[tc.from](t), tc.action)
			if err != nil {
				t.Fatal(err)
			}
			last := c.LastTransition()
			if c.Status != tc.to || last.Event != tc.event || last.From != tc.from {
				t.Fatalf("status=%s evento=%s from=%s", c.Status, last.Event, last.From)
			}
			if (tc.rej == nil) != (c.Rejection == nil) || (tc.rej != nil && *tc.rej != *c.Rejection) {
				t.Fatalf("rejeição = %+v", c.Rejection)
			}
		})
	}
	forbidden := []struct {
		from   Status
		action string
	}{
		{AwaitingAuthorisation, "extend"}, {Authorised, "authorise"}, {Authorised, "rejectByUser"},
		{Rejected, "authorise"}, {Rejected, "rejectByUser"}, {Rejected, "revoke"}, {Rejected, "extend"}, {Rejected, "revokedAtBank"},
	}
	for _, tc := range forbidden {
		t.Run(fmt.Sprintf("%s+%s->recusado", tc.from, tc.action), func(t *testing.T) {
			if _, err := act(start[tc.from](t), tc.action); err == nil || shared.KindOf(err) == "" {
				t.Fatalf("deveria recusar com erro de domínio, veio %v", err)
			}
		})
	}
}

func TestAguardandoExpiraEm60Minutos(t *testing.T) {
	c := fixture(t)
	exp, changed := c.ExpireIfNeeded(now.Add(61 * time.Minute))
	if !changed || exp.Status != Rejected || *exp.Rejection != (Rejection{ConsentExpired, ByASPSP}) || exp.LastTransition().Event != EventAuthorisationExpired {
		t.Fatalf("%+v", exp)
	}
	if _, err := c.Authorise(now.Add(61 * time.Minute)); shared.KindOf(err) != shared.KindInvalidConsentState {
		t.Fatalf("autorizar depois da janela: %v", err)
	}
	if _, changed := c.ExpireIfNeeded(now.Add(59 * time.Minute)); changed {
		t.Fatal("ainda na janela")
	}
}

func TestAutorizadoExpiraNaDataMaxima(t *testing.T) {
	c := must(t)(fixture(t).Authorise(now))
	exp, _ := c.ExpireIfNeeded(c.ExpiresAt)
	if exp.Status != Rejected || exp.Rejection.Reason != ConsentMaxDateReached || exp.LastTransition().Event != EventExpired {
		t.Fatalf("%+v", exp)
	}
	if err := c.EnsureCanRead(AccountsRead, c.ExpiresAt); shared.KindOf(err) != shared.KindConsentNotActive {
		t.Fatal(err)
	}
	if err := c.EnsureCanRead(FundsRead, now); shared.KindOf(err) != shared.KindConsentNotActive {
		t.Fatal("sem a permissão FUNDS_READ")
	}
}

func TestRegrasDeValidadeERenovacao(t *testing.T) {
	perms, _ := PermissionsFor([]DataGroup{GroupInvestimentos})
	if _, err := Requested(shared.MustCPF("52998224725"), "banco-a", "x", perms, now.Add(366*24*time.Hour), now, shared.NewConsentID()); err == nil {
		t.Fatal("no máximo 12 meses")
	}
	if _, err := Requested(shared.MustCPF("52998224725"), "banco-a", "x", perms, now, now, shared.NewConsentID()); err == nil {
		t.Fatal("deve estar no futuro")
	}
	c := must(t)(fixture(t).Authorise(now))
	if _, err := c.Extend(c.ExpiresAt.Add(-time.Hour), now); shared.KindOf(err) != shared.KindInvalidRequest {
		t.Fatal("nova data deve ser posterior")
	}
	ext := must(t)(c.Extend(c.ExpiresAt.Add(24*time.Hour), now))
	if ext.Extensions() != 1 || !ext.ExpiresAt.Equal(c.ExpiresAt.Add(24*time.Hour)) {
		t.Fatalf("%+v", ext)
	}
}

func TestHistoricoNaoECompartilhadoEntreCopias(t *testing.T) {
	base := must(t)(fixture(t).Authorise(now))
	a := must(t)(base.Revoke(now))
	b := must(t)(base.Extend(base.ExpiresAt.Add(time.Hour), now))
	if a.History[2].Event != EventRevokedByUser || b.History[2].Event != EventExtended || len(base.History) != 2 {
		t.Fatal("transições a partir do mesmo valor não podem se sobrescrever")
	}
	for i, tr := range b.History {
		if tr.Sequence != i+1 {
			t.Fatal("sequência contínua")
		}
	}
	if d := a.TimeToAuthorise(); d == nil || *d != 0 {
		t.Fatal("tempo para autorizar")
	}
}

func TestSyncSemMudancaQuandoRemotoAutorizado(t *testing.T) {
	c := must(t)(fixture(t).Authorise(now))
	if s := c.SyncWithTransmitter(Authorised, nil, now); len(s.History) != len(c.History) {
		t.Fatal("não deveria mudar")
	}
	s := c.SyncWithTransmitter(Rejected, nil, now)
	if s.Rejection.Reason != ConsentTechnicalIssue || s.LastTransition().Event != EventRejectedByTransmitter {
		t.Fatal("sem motivo remoto vira falha técnica")
	}
	var de *shared.DomainError
	_, err := s.Revoke(now)
	if !errors.As(err, &de) {
		t.Fatal("encerrado não pode ser revogado de novo")
	}
}
