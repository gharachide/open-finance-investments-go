// Package postgres implementa as portas de persistência sobre PostgreSQL (pgx v5). Testado com Neon e Supabase.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
	"github.com/gharachide/open-finance-investments-go/internal/security"
	"github.com/gharachide/open-finance-investments-go/migrations"
)

// Open cria o pool. Em serverless (Neon), use a connection string "-pooler" e um pool pequeno.
func Open(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.MaxConnIdleTime = 2 * time.Minute // devolve conexões cedo: deixa o Neon escalar a zero
	// PgBouncer em modo transaction (pooler do Neon/Supabase) não suporta prepared statements nomeados.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	return pgxpool.NewWithConfig(ctx, cfg)
}

// Migrate aplica as migrações embutidas (goose).
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	return goose.UpContext(ctx, db, ".")
}

// ---------- consentimentos ----------

type Consents struct{ DB *pgxpool.Pool }

func (r *Consents) Save(ctx context.Context, c consent.Consent) error {
	return pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		var reason, by *string
		if c.Rejection != nil {
			s1, s2 := string(c.Rejection.Reason), string(c.Rejection.RejectedBy)
			reason, by = &s1, &s2
		}
		_, err := tx.Exec(ctx, `
insert into consents (id, owner_cpf, institution_id, external_id, permissions, status, rejection_reason, rejected_by,
                      created_at, status_updated_at, expires_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
on conflict (id) do update set status = excluded.status, rejection_reason = excluded.rejection_reason,
    rejected_by = excluded.rejected_by, status_updated_at = excluded.status_updated_at, expires_at = excluded.expires_at`,
			c.ID.UUID(), c.Owner.Value(), string(c.InstitutionID), c.ExternalID, strings.Join(c.Permissions.Strings(), ","),
			string(c.Status), reason, by, c.CreatedAt, c.StatusUpdatedAt, c.ExpiresAt)
		if err != nil {
			return err
		}
		// Só insere as linhas novas do histórico; a PK (consent_id, sequence) impede duas gravações concorrentes
		// de escreverem a mesma transição.
		var known int
		if err := tx.QueryRow(ctx, `select coalesce(max(sequence), 0) from consent_transitions where consent_id = $1`, c.ID.UUID()).Scan(&known); err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for _, t := range c.History {
			if t.Sequence <= known {
				continue
			}
			var from, treason, tby *string
			if t.From != "" {
				s := string(t.From)
				from = &s
			}
			if t.Rejection != nil {
				s1, s2 := string(t.Rejection.Reason), string(t.Rejection.RejectedBy)
				treason, tby = &s1, &s2
			}
			batch.Queue(`insert into consent_transitions (consent_id, sequence, event, from_status, to_status, rejection_reason,
                         rejected_by, expires_at, occurred_at) values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				c.ID.UUID(), t.Sequence, string(t.Event), from, string(t.To), treason, tby, t.ExpiresAt, t.At)
		}
		if batch.Len() == 0 {
			return nil
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

const consentColumns = `id, owner_cpf, institution_id, external_id, permissions, status, rejection_reason, rejected_by,
created_at, status_updated_at, expires_at`

func (r *Consents) FindByID(ctx context.Context, id shared.ConsentID) (*consent.Consent, error) {
	list, err := r.query(ctx, `select `+consentColumns+` from consents where id = $1`, id.UUID())
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func (r *Consents) FindByOwner(ctx context.Context, owner shared.CPF) ([]consent.Consent, error) {
	return r.query(ctx, `select `+consentColumns+` from consents where owner_cpf = $1 order by created_at desc`, owner.Value())
}

func (r *Consents) FindOpen(ctx context.Context, limit int) ([]consent.Consent, error) {
	return r.query(ctx, `select `+consentColumns+` from consents where status <> 'REJECTED' order by status_updated_at limit $1`, limit)
}

// query carrega os consentimentos e os históricos em DUAS consultas (no Kotlin era 1 + N).
func (r *Consents) query(ctx context.Context, q string, args ...any) ([]consent.Consent, error) {
	rows, err := r.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []consent.Consent
	var ids []string // texto + cast explícito: o modo Exec (compatível com PgBouncer) não conhece o OID de uuid[]
	for rows.Next() {
		var (
			c                   consent.Consent
			id                  uuid.UUID
			cpf, inst, perms, s string
			reason, by          *string
		)
		if err := rows.Scan(&id, &cpf, &inst, &c.ExternalID, &perms, &s, &reason, &by, &c.CreatedAt, &c.StatusUpdatedAt, &c.ExpiresAt); err != nil {
			rows.Close()
			return nil, err
		}
		c.ID = shared.ConsentID(id)
		if c.Owner, err = shared.ParseCPF(cpf); err != nil {
			rows.Close()
			return nil, fmt.Errorf("consentimento %s com CPF inválido no banco", id)
		}
		c.InstitutionID, c.Status = shared.InstitutionID(inst), consent.Status(s)
		var ps []consent.Permission
		for _, p := range strings.Split(perms, ",") {
			if pp, ok := consent.ParsePermission(strings.TrimSpace(p)); ok {
				ps = append(ps, pp)
			}
		}
		c.Permissions = consent.NewPermissionSet(ps...)
		if reason != nil {
			c.Rejection = &consent.Rejection{Reason: consent.ParseRejectionReason(*reason), RejectedBy: consent.ParseRejectedBy(deref(by))}
		}
		c.CreatedAt, c.StatusUpdatedAt, c.ExpiresAt = c.CreatedAt.UTC(), c.StatusUpdatedAt.UTC(), c.ExpiresAt.UTC()
		out = append(out, c)
		ids = append(ids, id.String())
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	hist, err := r.DB.Query(ctx, `select consent_id, sequence, event, from_status, to_status, rejection_reason, rejected_by,
expires_at, occurred_at from consent_transitions where consent_id = any($1::uuid[]) order by consent_id, sequence`, ids)
	if err != nil {
		return nil, err
	}
	defer hist.Close()
	byID := map[uuid.UUID][]consent.Transition{}
	for hist.Next() {
		var (
			id               uuid.UUID
			t                consent.Transition
			ev, to           string
			from, reason, by *string
			expiresAt        *time.Time
		)
		if err := hist.Scan(&id, &t.Sequence, &ev, &from, &to, &reason, &by, &expiresAt, &t.At); err != nil {
			return nil, err
		}
		t.Event, t.To, t.From = consent.Event(ev), consent.Status(to), consent.Status(deref(from))
		t.At = t.At.UTC()
		if reason != nil {
			t.Rejection = &consent.Rejection{Reason: consent.ParseRejectionReason(*reason), RejectedBy: consent.ParseRejectedBy(deref(by))}
		}
		if expiresAt != nil {
			e := expiresAt.UTC()
			t.ExpiresAt = &e
		}
		byID[id] = append(byID[id], t)
	}
	for i := range out {
		out[i].History = byID[out[i].ID.UUID()]
	}
	return out, hist.Err()
}

// CountByInstitutionAndStatus alimenta o gauge de estoque (opcional, ver OFCI_DB_GAUGES).
func (r *Consents) CountByInstitutionAndStatus(ctx context.Context) (map[[2]string]int64, error) {
	rows, err := r.DB.Query(ctx, `select institution_id, status, count(*) from consents group by institution_id, status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]int64{}
	for rows.Next() {
		var inst, st string
		var n int64
		if err := rows.Scan(&inst, &st, &n); err != nil {
			return nil, err
		}
		out[[2]string{inst, st}] = n
	}
	return out, rows.Err()
}

// ---------- sessões ----------

type Sessions struct{ DB *pgxpool.Pool }

func (r *Sessions) Save(ctx context.Context, s auth.Session) error {
	_, err := r.DB.Exec(ctx, `insert into authorization_sessions (state, nonce, code_verifier, consent_id, institution_id, created_at, purpose)
values ($1, $2, $3, $4, $5, $6, $7)`, s.State, s.Nonce, s.PKCE.CodeVerifier, s.ConsentID.UUID(), string(s.InstitutionID), s.CreatedAt, string(s.Purpose))
	return err
}

// Consume é um "delete ... returning": atômico, cada state só pode ser usado uma vez mesmo com várias réplicas.
func (r *Sessions) Consume(ctx context.Context, state string) (*auth.Session, error) {
	var (
		s        auth.Session
		id       uuid.UUID
		verifier string
		inst     string
		purpose  string
	)
	// Só jornadas de compartilhamento de dados: se o banco for compartilhado com o serviço Kotlin durante a
	// migração, as sessões de Pix Automático (outro purpose) ficam intactas para ele.
	err := r.DB.QueryRow(ctx, `delete from authorization_sessions where state = $1 and purpose = 'DATA_SHARING'
returning state, nonce, code_verifier, consent_id, institution_id, created_at, purpose`, state).
		Scan(&s.State, &s.Nonce, &verifier, &id, &inst, &s.CreatedAt, &purpose)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.PKCE, s.ConsentID, s.InstitutionID, s.Purpose = auth.PKCE{CodeVerifier: verifier}, shared.ConsentID(id), shared.InstitutionID(inst), auth.Purpose(purpose)
	return &s, nil
}

func (r *Sessions) DeleteOlderThan(ctx context.Context, limit time.Time) (int, error) {
	tag, err := r.DB.Exec(ctx, `delete from authorization_sessions where created_at < $1`, limit)
	return int(tag.RowsAffected()), err
}

// ---------- cofre de tokens ----------

type Vault struct {
	DB     *pgxpool.Pool
	Cipher *security.TokenCipher
	Log    *slog.Logger
}

func (v *Vault) Store(ctx context.Context, id shared.ConsentID, t auth.TokenSet) error {
	access, err := v.Cipher.Encrypt(t.AccessToken)
	if err != nil {
		return err
	}
	var refresh *string
	if t.RefreshToken != "" {
		r, err := v.Cipher.Encrypt(t.RefreshToken)
		if err != nil {
			return err
		}
		refresh = &r
	}
	_, err = v.DB.Exec(ctx, `insert into consent_tokens (consent_id, access_token_encrypted, refresh_token_encrypted, expires_at, scope, updated_at)
values ($1, $2, $3, $4, $5, now())
on conflict (consent_id) do update set access_token_encrypted = excluded.access_token_encrypted,
    refresh_token_encrypted = excluded.refresh_token_encrypted, expires_at = excluded.expires_at, scope = excluded.scope, updated_at = now()`,
		id.UUID(), access, refresh, t.ExpiresAt, t.Scope)
	return err
}

// Find devolve nil quando os tokens não são legíveis com a chave atual (chave trocada ou efêmera após restart):
// para o usuário, isso equivale a "autorize de novo", em vez de um erro 500.
func (v *Vault) Find(ctx context.Context, id shared.ConsentID) (*auth.TokenSet, error) {
	var (
		access  string
		refresh *string
		t       auth.TokenSet
	)
	err := v.DB.QueryRow(ctx, `select access_token_encrypted, refresh_token_encrypted, expires_at, scope from consent_tokens where consent_id = $1`, id.UUID()).
		Scan(&access, &refresh, &t.ExpiresAt, &t.Scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.AccessToken, err = v.Cipher.Decrypt(access); err != nil {
		v.log().WarnContext(ctx, "tokens do consentimento ilegíveis com a chave atual", "consent_id", id.String(), "error", err)
		return nil, nil
	}
	if refresh != nil {
		if t.RefreshToken, err = v.Cipher.Decrypt(*refresh); err != nil {
			return nil, nil
		}
	}
	return &t, nil
}

func (v *Vault) Delete(ctx context.Context, id shared.ConsentID) error {
	_, err := v.DB.Exec(ctx, `delete from consent_tokens where consent_id = $1`, id.UUID())
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (v *Vault) log() *slog.Logger {
	if v.Log == nil {
		return slog.Default()
	}
	return v.Log
}

// ---------- lock distribuído da renovação de tokens ----------

// RefreshLock implementa app.RefreshLock com pg_advisory_xact_lock: o lock vale para todas as réplicas que usam
// o mesmo banco e é liberado sozinho no fim da transação (commit, rollback ou conexão perdida), então não há
// lock "esquecido" se o processo morrer no meio da renovação. A forma _xact_ funciona atrás do PgBouncer em
// modo transação (Neon pooled); a forma de sessão não funcionaria.
//
// Pool próprio: a transação do lock segura uma conexão enquanto a renovação fala com a transmissora, e quem
// segura o lock ainda precisa de outra conexão para ler e gravar o cofre. Se as duas coisas viessem do mesmo
// pool, réplicas esperando o lock poderiam ocupar todas as conexões e travar quem o detém. Com DB separado do
// pool principal, isso não acontece: no pior caso, a espera é pela conexão do pool de locks, limitada por
// Timeout. Renovações são raras (uma por consentimento a cada ~15 min de uso), então 2 conexões bastam.
type RefreshLock struct {
	DB      *pgxpool.Pool // pool dedicado (OpenLockPool); nunca o pool usado pelos repositórios
	Timeout time.Duration // espera máxima por conexão + lock (padrão 10 s)
}

// OpenLockPool abre o pool dedicado do RefreshLock.
func OpenLockPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) { return Open(ctx, dsn, 2) }

// lockNamespace separa estes locks de outros advisory locks que a aplicação venha a usar no mesmo banco.
const lockNamespace = "ofci:token-refresh:"

// LockKey é a chave bigint do advisory lock de um consentimento (FNV-1a 64 do namespace + UUID). Uma colisão
// entre dois consentimentos só serializaria as duas renovações, nunca misturaria tokens.
func LockKey(id shared.ConsentID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(lockNamespace + id.String()))
	return int64(h.Sum64())
}

func (l *RefreshLock) WithLock(ctx context.Context, id shared.ConsentID, fn func(ctx context.Context) error) error {
	timeout := l.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	// O prazo vale para conseguir a conexão e o lock; a renovação em si segue com o ctx original.
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := l.DB.Acquire(waitCtx)
	if err != nil {
		return fmt.Errorf("lock de renovação do consentimento %s: sem conexão: %w", id, err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // depois do commit é no-op
	// lock_timeout em milissegundos; set_config(..., true) vale só para esta transação
	if _, err := tx.Exec(ctx, `select set_config('lock_timeout', $1, true)`, fmt.Sprintf("%d", timeout.Milliseconds())); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, LockKey(id)); err != nil {
		return fmt.Errorf("lock de renovação do consentimento %s: %w", id, err)
	}
	if err := fn(ctx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
