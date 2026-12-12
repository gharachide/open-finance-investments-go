// Package app contém os casos de uso (camada de aplicação da arquitetura hexagonal) e as portas que os
// adaptadores implementam. Não conhece HTTP, SQL, Prometheus nem OpenTelemetry.
package app

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/investment"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// ---------- Persistência ----------

type ConsentRepository interface {
	// Save grava o agregado e as linhas novas do histórico, atomicamente.
	Save(ctx context.Context, c consent.Consent) error
	// FindByID devolve (nil, nil) se não existir.
	FindByID(ctx context.Context, id shared.ConsentID) (*consent.Consent, error)
	// FindByOwner ordena do mais recente para o mais antigo.
	FindByOwner(ctx context.Context, owner shared.CPF) ([]consent.Consent, error)
	// FindOpen devolve consentimentos que ainda podem mudar sozinhos (aguardando ou autorizados).
	FindOpen(ctx context.Context, limit int) ([]consent.Consent, error)
}

type SessionRepository interface {
	Save(ctx context.Context, s auth.Session) error
	// Consume busca e remove atomicamente: cada state só pode ser usado uma vez. (nil, nil) se não existir.
	Consume(ctx context.Context, state string) (*auth.Session, error)
	DeleteOlderThan(ctx context.Context, limit time.Time) (int, error)
}

// TokenVault guarda os tokens cifrados em repouso.
type TokenVault interface {
	Store(ctx context.Context, id shared.ConsentID, t auth.TokenSet) error
	// Find devolve (nil, nil) se não houver tokens (ou se não forem legíveis com a chave atual).
	Find(ctx context.Context, id shared.ConsentID) (*auth.TokenSet, error)
	Delete(ctx context.Context, id shared.ConsentID) error
}

// Institution é uma transmissora como publicada no Diretório Central.
type Institution struct {
	ID         shared.InstitutionID
	Name       string
	CNPJ       string
	Issuer     string
	APIBaseURL string
}

type InstitutionDirectory interface {
	All() []Institution
	Find(id shared.InstitutionID) (Institution, bool)
}

// ---------- Transmissora (Open Finance Brasil) ----------

type ConsentCreation struct {
	Owner       shared.CPF
	Permissions consent.PermissionSet
	ExpiresAt   time.Time
}

type RemoteConsent struct {
	ExternalID  string
	Status      consent.Status
	Permissions consent.PermissionSet
	ExpiresAt   *time.Time
	Rejection   *consent.Rejection
}

// CustomerContext: dados do usuário presente, exigidos pela especificação para renovar.
type CustomerContext struct {
	IPAddress string
	UserAgent string
}

// ConsentGateway fala com a Consents API e o servidor de autorização no perfil FAPI-BR.
type ConsentGateway interface {
	CreateConsent(ctx context.Context, inst Institution, req ConsentCreation) (RemoteConsent, error)
	FetchConsent(ctx context.Context, inst Institution, externalID string) (RemoteConsent, error)
	RevokeConsent(ctx context.Context, inst Institution, externalID string) error
	// AuthorizationURL envia a autorização via PAR e devolve para onde redirecionar o usuário.
	AuthorizationURL(ctx context.Context, inst Institution, c consent.Consent, s auth.Session) (*url.URL, error)
	// ExchangeCode troca o code por tokens e confere que o access token está vinculado ao nosso certificado.
	ExchangeCode(ctx context.Context, inst Institution, code string, s auth.Session) (auth.TokenSet, error)
	ExtendConsent(ctx context.Context, inst Institution, c consent.Consent, newExpiration time.Time, cust CustomerContext) (RemoteConsent, error)
}

// InvestmentsGateway lê as APIs de investimentos permitidas pelo consentimento.
// Um 401 da transmissora vira ErrConsentRejectedAtTransmitter.
type InvestmentsGateway interface {
	Positions(ctx context.Context, inst Institution, c consent.Consent, products []investment.Product) ([]investment.Position, error)
}

// ErrConsentRejectedAtTransmitter: a transmissora recusou o token do consentimento (HTTP 401 numa API de dados).
var ErrConsentRejectedAtTransmitter = errors.New("a transmissora recusou o token do consentimento")

// ---------- Observabilidade ----------

// ConsentEvents recebe cada transição nova (métrica, auditoria, tópico...).
type ConsentEvents interface {
	Transitioned(ctx context.Context, c consent.Consent, t consent.Transition)
}

// InvestmentEvents recebe o resultado de cada consolidação.
type InvestmentEvents interface {
	Consolidated(ctx context.Context, r PortfolioResult)
}

// Tracer abre spans de negócio sem acoplar o núcleo ao OpenTelemetry.
type Tracer interface {
	Span(ctx context.Context, name string, attrs map[string]string) (context.Context, func(err error))
}

type noopTracer struct{}

func (noopTracer) Span(ctx context.Context, _ string, _ map[string]string) (context.Context, func(error)) {
	return ctx, func(error) {}
}

type noopEvents struct{}

func (noopEvents) Transitioned(context.Context, consent.Consent, consent.Transition) {}
func (noopEvents) Consolidated(context.Context, PortfolioResult)                     {}

// NoopTracer e NoopEvents são os padrões (deixam os testes simples).
var (
	NoopTracer Tracer = noopTracer{}
	NoopEvents        = noopEvents{}
)

// span executa fn dentro de um span.
func span[T any](ctx context.Context, tr Tracer, name string, attrs map[string]string, fn func(context.Context) (T, error)) (T, error) {
	ctx, end := tr.Span(ctx, name, attrs)
	v, err := fn(ctx)
	end(err)
	return v, err
}

// RefreshLock serializa a renovação dos tokens de um consentimento. O refresh_token é rotativo (cada um vale uma
// vez): se duas réplicas renovarem ao mesmo tempo, a segunda recebe invalid_grant e o consentimento seria dado
// como encerrado. Com uma réplica basta um mutex do processo; com várias, o lock precisa ser compartilhado
// (Postgres: pg_advisory_xact_lock).
type RefreshLock interface {
	WithLock(ctx context.Context, id shared.ConsentID, fn func(ctx context.Context) error) error
}

// LocalRefreshLock é o lock do processo (uma réplica, ou repositórios em memória).
type LocalRefreshLock struct{ locks sync.Map } // shared.ConsentID -> *sync.Mutex

func (l *LocalRefreshLock) WithLock(ctx context.Context, id shared.ConsentID, fn func(ctx context.Context) error) error {
	m, _ := l.locks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return fn(ctx)
}
