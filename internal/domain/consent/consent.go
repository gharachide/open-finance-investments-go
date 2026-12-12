package consent

import (
	"slices"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// Status da Consents API v3. Não existe REVOKED nem EXPIRED: tudo que encerra vira REJECTED com um motivo.
type Status string

const (
	AwaitingAuthorisation Status = "AWAITING_AUTHORISATION"
	Authorised            Status = "AUTHORISED"
	Rejected              Status = "REJECTED"
)

// RejectionReason é o `rejection.reason.code` da especificação.
type RejectionReason string

const (
	ConsentExpired           RejectionReason = "CONSENT_EXPIRED"
	CustomerManuallyRejected RejectionReason = "CUSTOMER_MANUALLY_REJECTED"
	CustomerManuallyRevoked  RejectionReason = "CUSTOMER_MANUALLY_REVOKED"
	ConsentMaxDateReached    RejectionReason = "CONSENT_MAX_DATE_REACHED"
	ConsentTechnicalIssue    RejectionReason = "CONSENT_TECHNICAL_ISSUE"
	InternalSecurityIssue    RejectionReason = "INTERNAL_SECURITY_ISSUE"
)

var allReasons = []RejectionReason{
	ConsentExpired, CustomerManuallyRejected, CustomerManuallyRevoked,
	ConsentMaxDateReached, ConsentTechnicalIssue, InternalSecurityIssue,
}

// ParseRejectionReason cai em CONSENT_TECHNICAL_ISSUE para códigos desconhecidos (compatibilidade evolutiva).
func ParseRejectionReason(s string) RejectionReason {
	if slices.Contains(allReasons, RejectionReason(s)) {
		return RejectionReason(s)
	}
	return ConsentTechnicalIssue
}

// RejectedBy é o `rejection.rejectedBy`: quem encerrou o consentimento.
type RejectedBy string

const (
	ByUser  RejectedBy = "USER"
	ByASPSP RejectedBy = "ASPSP"
	ByTPP   RejectedBy = "TPP"
)

func ParseRejectedBy(s string) RejectedBy {
	switch RejectedBy(s) {
	case ByUser, ByTPP:
		return RejectedBy(s)
	}
	return ByASPSP
}

type Rejection struct {
	Reason     RejectionReason
	RejectedBy RejectedBy
}

// Event é o que causou cada transição. O status da especificação é pobre de propósito; o evento é o que
// produto e suporte precisam saber (recusou na tela do banco? revogou pelo app do banco? o prazo acabou?).
type Event string

const (
	EventRequested             Event = "REQUESTED"
	EventAuthorised            Event = "AUTHORISED"
	EventRejectedByUser        Event = "REJECTED_BY_USER"
	EventAuthorisationExpired  Event = "AUTHORISATION_EXPIRED"
	EventRevokedByUser         Event = "REVOKED_BY_USER"
	EventRevokedAtTransmitter  Event = "REVOKED_AT_TRANSMITTER"
	EventExpired               Event = "EXPIRED"
	EventExtended              Event = "EXTENDED"
	EventRejectedByTransmitter Event = "REJECTED_BY_TRANSMITTER"
)

var eventDescriptions = map[Event]string{
	EventRequested:             "Consentimento criado na transmissora, aguardando o usuário",
	EventAuthorised:            "Usuário autorizou na transmissora",
	EventRejectedByUser:        "Usuário recusou na tela da transmissora",
	EventAuthorisationExpired:  "Usuário não autorizou dentro de 60 minutos",
	EventRevokedByUser:         "Usuário revogou pelo OFCI",
	EventRevokedAtTransmitter:  "Revogação detectada na transmissora (ex.: pelo app do banco)",
	EventExpired:               "Data máxima do consentimento atingida",
	EventExtended:              "Consentimento renovado (nova data de expiração)",
	EventRejectedByTransmitter: "Transmissora rejeitou o consentimento",
}

func (e Event) Description() string { return eventDescriptions[e] }

// Transition é uma linha do histórico (trilha de auditoria). Sequence é contínua por consentimento.
type Transition struct {
	Sequence  int
	Event     Event
	From      Status // "" na primeira transição
	To        Status
	At        time.Time
	Rejection *Rejection
	ExpiresAt *time.Time
}

const (
	// AuthorisationWindow é o tempo que o usuário tem para autorizar na transmissora.
	AuthorisationWindow = 60 * time.Minute
	// MaxValidity é a política do OFCI: consentimentos de até 12 meses.
	MaxValidity = 365 * 24 * time.Hour
)

// Consent é o agregado do consentimento.
//
//	                       Authorise()                     Extend()
//	AWAITING_AUTHORISATION ──────────▶ AUTHORISED ◀───────────────┐
//	       │                               │ │                    │
//	       │ RejectByUser()                │ └────────────────────┘
//	       │ expira em 60 min              │ Revoke() · revogado na transmissora
//	       ▼                               ▼ expira na data máxima
//	    REJECTED ◀─────────────────────────┘
//
// Tem semântica de valor: cada transição devolve uma cópia com uma linha a mais em History
// (o slice é clonado, nunca compartilhado). REJECTED é terminal.
type Consent struct {
	ID              shared.ConsentID
	Owner           shared.CPF
	InstitutionID   shared.InstitutionID
	ExternalID      string
	Permissions     PermissionSet
	Status          Status
	CreatedAt       time.Time
	StatusUpdatedAt time.Time
	ExpiresAt       time.Time
	Rejection       *Rejection
	History         []Transition
}

// Requested cria o consentimento recém-registrado na transmissora.
func Requested(owner shared.CPF, inst shared.InstitutionID, externalID string, perms PermissionSet,
	expiresAt, now time.Time, id shared.ConsentID) (Consent, error) {
	if err := ValidateExpiration(expiresAt, now); err != nil {
		return Consent{}, err
	}
	if !perms.Has(ResourcesRead) {
		return Consent{}, shared.InvalidRequest("RESOURCES_READ é obrigatória")
	}
	exp := expiresAt
	return Consent{
		ID: id, Owner: owner, InstitutionID: inst, ExternalID: externalID, Permissions: perms,
		Status: AwaitingAuthorisation, CreatedAt: now, StatusUpdatedAt: now, ExpiresAt: expiresAt,
		History: []Transition{{Sequence: 1, Event: EventRequested, To: AwaitingAuthorisation, At: now, ExpiresAt: &exp}},
	}, nil
}

// ValidateExpiration: no futuro e no máximo 12 meses.
func ValidateExpiration(expiresAt, now time.Time) error {
	if !expiresAt.After(now) {
		return shared.InvalidRequest("A data de expiração deve estar no futuro")
	}
	if expiresAt.After(now.Add(MaxValidity)) {
		return shared.InvalidRequest("O consentimento pode valer no máximo 12 meses")
	}
	return nil
}

func (c Consent) Extensions() int {
	n := 0
	for _, t := range c.History {
		if t.Event == EventExtended {
			n++
		}
	}
	return n
}

func (c Consent) LastTransition() *Transition {
	if len(c.History) == 0 {
		return nil
	}
	t := c.History[len(c.History)-1]
	return &t
}

func (c Consent) Authorise(now time.Time) (Consent, error) {
	if err := c.requireNotExpired(now); err != nil {
		return c, err
	}
	if err := c.requireStatus(AwaitingAuthorisation, "autorizar"); err != nil {
		return c, err
	}
	return c.transition(EventAuthorised, Authorised, now, nil, nil), nil
}

func (c Consent) RejectByUser(now time.Time) (Consent, error) {
	if err := c.requireStatus(AwaitingAuthorisation, "recusar"); err != nil {
		return c, err
	}
	return c.reject(EventRejectedByUser, Rejection{CustomerManuallyRejected, ByUser}, now), nil
}

// RejectByTransmitter: a transmissora devolveu outro status após a autorização. Idempotente.
func (c Consent) RejectByTransmitter(reason RejectionReason, now time.Time) Consent {
	if c.Status == Rejected {
		return c
	}
	return c.reject(EventRejectedByTransmitter, Rejection{reason, ByASPSP}, now)
}

// Revoke é a revogação feita pelo usuário no OFCI (DELETE /consents/{id} na transmissora).
func (c Consent) Revoke(now time.Time) (Consent, error) {
	if err := c.requireNotExpired(now); err != nil {
		return c, err
	}
	switch c.Status {
	case Authorised:
		return c.reject(EventRevokedByUser, Rejection{CustomerManuallyRevoked, ByUser}, now), nil
	case AwaitingAuthorisation:
		return c.reject(EventRejectedByUser, Rejection{CustomerManuallyRejected, ByUser}, now), nil
	default:
		return c, shared.InvalidState("Consentimento %s já está encerrado", c.ID)
	}
}

// SyncWithTransmitter aplica o status lido no GET /consents/{id}. É assim que o OFCI descobre uma
// revogação feita fora dele (no app do banco).
func (c Consent) SyncWithTransmitter(remote Status, remoteRejection *Rejection, now time.Time) Consent {
	current, _ := c.ExpireIfNeeded(now)
	if current.Status == Rejected || remote != Rejected {
		return current
	}
	rej := Rejection{ConsentTechnicalIssue, ByASPSP}
	if remoteRejection != nil {
		rej = *remoteRejection
	}
	event := EventRejectedByTransmitter
	switch rej.Reason {
	case CustomerManuallyRevoked:
		event = EventRevokedAtTransmitter
	case ConsentMaxDateReached:
		event = EventExpired
	case ConsentExpired:
		event = EventAuthorisationExpired
	case CustomerManuallyRejected:
		event = EventRejectedByUser
	}
	return current.reject(event, rej, now)
}

// Extend é a renovação (POST /consents/{id}/extends). Só para consentimentos autorizados e vigentes.
func (c Consent) Extend(newExpiration, now time.Time) (Consent, error) {
	if err := c.requireNotExpired(now); err != nil {
		return c, err
	}
	if err := c.requireStatus(Authorised, "renovar"); err != nil {
		return c, err
	}
	if !newExpiration.After(c.ExpiresAt) {
		return c, shared.InvalidRequest("A nova data deve ser posterior à expiração atual (%s)", c.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if err := ValidateExpiration(newExpiration, now); err != nil {
		return c, err
	}
	exp := newExpiration
	return c.transition(EventExtended, Authorised, now, nil, &exp), nil
}

// ExpireIfNeeded aplica as regras de expiração: aguardando autorização expira em 60 minutos
// (CONSENT_EXPIRED) e autorizado expira na data máxima (CONSENT_MAX_DATE_REACHED). changed indica
// se houve transição.
func (c Consent) ExpireIfNeeded(now time.Time) (Consent, bool) {
	switch {
	case c.Status == AwaitingAuthorisation && now.After(c.CreatedAt.Add(AuthorisationWindow)):
		return c.reject(EventAuthorisationExpired, Rejection{ConsentExpired, ByASPSP}, now), true
	case c.Status == Authorised && !now.Before(c.ExpiresAt):
		return c.reject(EventExpired, Rejection{ConsentMaxDateReached, ByASPSP}, now), true
	}
	return c, false
}

func (c Consent) IsActive(now time.Time) bool {
	cur, _ := c.ExpireIfNeeded(now)
	return cur.Status == Authorised
}

func (c Consent) EnsureCanRead(p Permission, now time.Time) error {
	if !c.IsActive(now) {
		return shared.NotActive("Consentimento %s não está ativo", c.ID)
	}
	if !c.Permissions.Has(p) {
		return shared.NotActive("Consentimento %s não concede %s", c.ID, p)
	}
	return nil
}

// TimeToAuthorise é quanto o usuário levou para autorizar (nil se não autorizou).
func (c Consent) TimeToAuthorise() *time.Duration {
	for _, t := range c.History {
		if t.Event == EventAuthorised {
			d := t.At.Sub(c.CreatedAt)
			return &d
		}
	}
	return nil
}

func (c Consent) requireStatus(expected Status, action string) error {
	if c.Status != expected {
		return shared.InvalidState("Não é possível %s o consentimento %s no status %s", action, c.ID, c.Status)
	}
	return nil
}

func (c Consent) requireNotExpired(now time.Time) error {
	if cur, changed := c.ExpireIfNeeded(now); changed {
		return shared.InvalidState("Consentimento %s expirou (%s)", c.ID, cur.Rejection.Reason)
	}
	return nil
}

func (c Consent) reject(e Event, r Rejection, now time.Time) Consent {
	return c.transition(e, Rejected, now, &r, nil)
}

func (c Consent) transition(e Event, to Status, now time.Time, r *Rejection, expiresAt *time.Time) Consent {
	next := c
	next.Status = to
	if to != c.Status {
		next.StatusUpdatedAt = now
	}
	if r != nil {
		next.Rejection = r
	}
	if expiresAt != nil {
		next.ExpiresAt = *expiresAt
	}
	// Clona antes do append: sem isso duas transições a partir do mesmo valor poderiam
	// escrever no mesmo array subjacente (o "imutável" do Kotlin vira cópia explícita em Go).
	next.History = append(slices.Clip(slices.Clone(c.History)), Transition{
		Sequence: len(c.History) + 1, Event: e, From: c.Status, To: to, At: now, Rejection: r, ExpiresAt: expiresAt,
	})
	return next
}
