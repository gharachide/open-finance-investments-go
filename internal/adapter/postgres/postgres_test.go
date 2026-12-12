package postgres_test

// Teste de integração. Roda só com OFCI_TEST_DATABASE_URL (o CI sobe um Postgres de serviço):
//
//	OFCI_TEST_DATABASE_URL=postgres://ofci:ofci@localhost:5432/ofci?sslmode=disable go test ./internal/adapter/postgres/
//
// Cenário principal: o serviço Go adota um banco criado pelo Flyway do projeto Kotlin (V1 + V2), lê o que o
// Kotlin gravou (inclusive o token cifrado pelo TokenCipher.kt) e continua gravando sem violar as constraints.

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/postgres"
	"github.com/gharachide/open-finance-investments-go/internal/domain/auth"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
	"github.com/gharachide/open-finance-investments-go/internal/security"
)

//go:embed testdata/V1__consents.sql
var kotlinV1 string

//go:embed testdata/V2__pix_automatico.sql
var kotlinV2 string

const (
	kotlinKey    = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	kotlinCipher = "b/O8URP36kVhYITb5IOwNCO+IEGKHuAQt3eRUTvybNzc8d+UdLx9qqCpX1RTdW0ga3Szxg6BQKj0G6k4pTGv7N2zXT/KFl6uNjVHjpgwAAM="
	kotlinPlain  = "eyJhbGciOiJQUzI1NiJ9.token-emitido-pela-transmissora"
)

func TestAdoptsTheKotlinDatabase(t *testing.T) {
	dsn := os.Getenv("OFCI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OFCI_TEST_DATABASE_URL não definida")
	}
	ctx := context.Background()
	admin, err := postgres.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "kotlin_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "drop schema "+schema+" cascade")

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	pool, err := postgres.Open(ctx, dsn+sep+"search_path="+schema, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// 1. banco como o Flyway do Kotlin deixou
	for _, sql := range []string{kotlinV1, kotlinV2} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.New()
	created := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`insert into consents values ($1, '52998224725', 'banco-a', 'urn:bancoa:abc', 'RESOURCES_READ,BANK_FIXED_INCOMES_READ',
		'AUTHORISED', null, null, $2, $3, $4)`, id, created, created.Add(time.Minute), created.AddDate(1, 0, 0))
	mustExec(`insert into consent_transitions values ($1, 1, 'REQUESTED', null, 'AWAITING_AUTHORISATION', null, null, $2, $3),
		($1, 2, 'AUTHORISED', 'AWAITING_AUTHORISATION', 'AUTHORISED', null, null, null, $4)`, id, created.AddDate(1, 0, 0), created, created.Add(time.Minute))
	mustExec(`insert into consent_tokens (consent_id, access_token_encrypted, expires_at, scope) values ($1, $2, $3, 'openid consent:x')`,
		id, kotlinCipher, created.Add(time.Hour))

	// 2. o Go aplica as próprias migrações por cima (if not exists) sem erro
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// 3. lê o que o Kotlin gravou
	repo := &postgres.Consents{DB: pool}
	list, err := repo.FindByOwner(ctx, shared.MustCPF("52998224725"))
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	c := list[0]
	if c.Status != consent.Authorised || len(c.History) != 2 || c.History[1].Event != consent.EventAuthorised {
		t.Fatalf("%+v", c)
	}
	if !c.Permissions.Has(consent.BankFixedIncomesRead) {
		t.Fatalf("permissões: %v", c.Permissions.Strings())
	}
	cipher, _ := security.NewTokenCipher(kotlinKey, true, nil)
	vault := &postgres.Vault{DB: pool, Cipher: cipher}
	ts, err := vault.Find(ctx, c.ID)
	if err != nil || ts == nil || ts.AccessToken != kotlinPlain {
		t.Fatalf("token do Kotlin: %+v %v", ts, err)
	}

	// 4. continua gravando: revogação + nova transição respeitam as constraints do Kotlin
	now := created.Add(48 * time.Hour)
	revoked, err := c.Revoke(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, revoked); err != nil {
		t.Fatal(err)
	}
	again, _ := repo.FindByID(ctx, c.ID)
	if again.Status != consent.Rejected || len(again.History) != 3 || again.Rejection.Reason != consent.CustomerManuallyRevoked {
		t.Fatalf("%+v", again)
	}
	// salvar de novo o mesmo agregado não duplica histórico
	if err := repo.Save(ctx, revoked); err != nil {
		t.Fatal(err)
	}
	if again, _ = repo.FindByID(ctx, c.ID); len(again.History) != 3 {
		t.Fatalf("histórico duplicado: %d", len(again.History))
	}

	// 5. cofre: grava no formato do Kotlin, e token ilegível vira "autorize de novo" (nil), não erro 500
	if err := vault.Store(ctx, c.ID, auth.TokenSet{AccessToken: "novo", RefreshToken: "r", ExpiresAt: now.Add(time.Hour), Scope: "s"}); err != nil {
		t.Fatal(err)
	}
	var enc string
	_ = pool.QueryRow(ctx, `select access_token_encrypted from consent_tokens where consent_id = $1`, id).Scan(&enc)
	if p, err := cipher.Decrypt(enc); err != nil || p != "novo" {
		t.Fatalf("formato do cofre: %v", err)
	}
	otherKey, _ := security.NewTokenCipher("", false, nil)
	if ts, err := (&postgres.Vault{DB: pool, Cipher: otherKey}).Find(ctx, c.ID); err != nil || ts != nil {
		t.Fatalf("chave errada deveria dar nil: %+v %v", ts, err)
	}

	// 6. sessões: state de uso único, com purpose (coluna da V2)
	sessions := &postgres.Sessions{DB: pool}
	s := auth.StartSession(shared.NewConsentID(), "banco-b", now)
	if err := sessions.Save(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got, err := sessions.Consume(ctx, s.State); err != nil || got == nil || got.Nonce != s.Nonce {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ := sessions.Consume(ctx, s.State); got != nil {
		t.Fatal("state consumido duas vezes")
	}
	// sessão de Pix Automático (gravada pelo Kotlin) não é consumida pelo serviço Go
	pix := auth.StartSession(shared.NewConsentID(), "banco-a", now)
	pix.Purpose = auth.RecurringPayment
	if err := sessions.Save(ctx, pix); err != nil {
		t.Fatal(err)
	}
	if got, _ := sessions.Consume(ctx, pix.State); got != nil {
		t.Fatal("o Go não pode consumir a jornada de Pix Automático")
	}
	var left int
	_ = pool.QueryRow(ctx, `select count(*) from authorization_sessions where state = $1`, pix.State).Scan(&left)
	if left != 1 {
		t.Fatal("sessão de Pix Automático apagada")
	}

	counts, err := repo.CountByInstitutionAndStatus(ctx)
	if err != nil || counts[[2]string{"banco-a", "REJECTED"}] != 1 {
		t.Fatalf("%v %v", counts, err)
	}
}

func pools(t *testing.T, n int) []*pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("OFCI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OFCI_TEST_DATABASE_URL não definida")
	}
	var out []*pgxpool.Pool
	for i := 0; i < n; i++ {
		p, err := postgres.Open(context.Background(), dsn, 4)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		out = append(out, p)
	}
	return out
}

// Duas "réplicas" (pools separados) nunca entram ao mesmo tempo na renovação do mesmo consentimento.
func TestRefreshLockSerializesAcrossReplicas(t *testing.T) {
	ps := pools(t, 2)
	locks := []*postgres.RefreshLock{{DB: ps[0]}, {DB: ps[1]}}
	id := shared.NewConsentID()
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(l *postgres.RefreshLock) {
			defer wg.Done()
			err := l.WithLock(context.Background(), id, func(context.Context) error {
				n := inside.Add(1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
				inside.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}(locks[i%2])
	}
	wg.Wait()
	if maxInside.Load() != 1 {
		t.Fatalf("%d renovações simultâneas do mesmo consentimento", maxInside.Load())
	}
}

// Consentimentos diferentes não esperam um pelo outro.
func TestRefreshLockIsPerConsent(t *testing.T) {
	ps := pools(t, 2)
	a, b := &postgres.RefreshLock{DB: ps[0]}, &postgres.RefreshLock{DB: ps[1]}
	entered := make(chan struct{})
	release := make(chan struct{})
	go a.WithLock(context.Background(), shared.NewConsentID(), func(context.Context) error {
		close(entered)
		<-release
		return nil
	})
	<-entered
	defer close(release)
	ok := make(chan error, 1)
	go func() {
		ok <- b.WithLock(context.Background(), shared.NewConsentID(), func(context.Context) error { return nil })
	}()
	select {
	case err := <-ok:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lock de outro consentimento bloqueou")
	}
}

// Se outra réplica segura o lock por tempo demais, a espera termina com erro (não empilha conexões).
func TestRefreshLockTimesOut(t *testing.T) {
	ps := pools(t, 2)
	id := shared.NewConsentID()
	holder, waiter := &postgres.RefreshLock{DB: ps[0]}, &postgres.RefreshLock{DB: ps[1], Timeout: 200 * time.Millisecond}
	entered := make(chan struct{})
	release := make(chan struct{})
	go holder.WithLock(context.Background(), id, func(context.Context) error {
		close(entered)
		<-release
		return nil
	})
	<-entered
	defer close(release)
	start := time.Now()
	err := waiter.WithLock(context.Background(), id, func(context.Context) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("esperava timeout do lock, veio %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout não respeitado")
	}
	// erro na função propaga e o lock é liberado (rollback)
	boom := errors.New("falha na transmissora")
	if err := holder.WithLock(context.Background(), shared.NewConsentID(), func(context.Context) error { return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
}
