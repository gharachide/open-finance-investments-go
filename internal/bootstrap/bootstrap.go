// Package bootstrap monta a aplicação a partir da configuração: é o "Spring context" deste projeto, só que
// explícito. main.go e os testes ponta a ponta usam o mesmo código de montagem.
package bootstrap

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/httpapi"
	"github.com/gharachide/open-finance-investments-go/internal/adapter/memory"
	"github.com/gharachide/open-finance-investments-go/internal/adapter/ofb"
	"github.com/gharachide/open-finance-investments-go/internal/adapter/postgres"
	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/config"
	"github.com/gharachide/open-finance-investments-go/internal/mock"
	"github.com/gharachide/open-finance-investments-go/internal/observability"
	"github.com/gharachide/open-finance-investments-go/internal/pki"
	"github.com/gharachide/open-finance-investments-go/internal/security"
)

// App é a aplicação montada.
type App struct {
	Cfg       config.Config
	Handler   http.Handler
	Consents  *app.ConsentContext
	Portfolio *app.Portfolio
	Directory *ofb.Directory
	Mock      *mock.Server // nil com OFCI_MOCK=off
	Client    *ofb.Client
	Tokens    *ofb.ConsentTokens
	// RefreshLock: pg_advisory_xact_lock com Postgres (várias réplicas), mutex do processo em memória.
	RefreshLock app.RefreshLock
	Metrics     *observability.Metrics
	PKI         pki.Files
	Log         *slog.Logger

	pool     *pgxpool.Pool
	lockPool *pgxpool.Pool
	mtlsLn   net.Listener
	mtlsSrv  *http.Server
	wg       sync.WaitGroup
	shutdown []func(context.Context) error
}

// Options permite injetar listeners já abertos (testes usam portas aleatórias) e o relógio.
type Options struct {
	// HTTPListener: o listener do servidor principal. Usado para descobrir a porta real (URLs internas do mock).
	HTTPListener net.Listener
	// MockMTLSListener: listener TCP do back-channel mTLS do mock embutido. Nil = abre em Cfg.MockMTLSAddr.
	MockMTLSListener net.Listener
	Clock            func() time.Time
}

// Build monta tudo. Não inicia goroutines de fundo nem servidores: isso é Start.
func Build(ctx context.Context, cfg config.Config, log *slog.Logger, opt Options) (*App, error) {
	if opt.Clock == nil {
		opt.Clock = time.Now
	}
	a := &App{Cfg: cfg, Log: log, Metrics: observability.NewMetrics()}
	ok := false
	defer func() {
		if !ok {
			a.Close(context.Background())
		}
	}()

	// ---- PKI de desenvolvimento (só se ainda não existir) ----
	files, err := pki.Generate(cfg.PKIDir, []string{"localhost", "mock-transmitter"}, false)
	if err != nil {
		return nil, fmt.Errorf("pki: %w", err)
	}
	a.PKI = files
	clientCert, err := pki.LoadKeyPair(files.ClientCert(), files.ClientKey())
	if err != nil {
		return nil, err
	}
	roots, err := pki.LoadCertPool(files.CACert())
	if err != nil {
		return nil, err
	}

	// ---- segredos ----
	signing, err := security.LoadSigningKey(cfg.SigningKeyPath, cfg.SigningKeyPEM, cfg.Production(), log)
	if err != nil {
		return nil, err
	}
	cipher, err := security.NewTokenCipher(cfg.TokenEncryptionKey, cfg.Production(), log)
	if err != nil {
		return nil, err
	}

	// ---- persistência ----
	var (
		consents app.ConsentRepository
		sessions app.SessionRepository
		vault    app.TokenVault
		ready    func(context.Context) error
		lock     app.RefreshLock = &app.LocalRefreshLock{}
	)
	if cfg.DatabaseURL != "" {
		pool, err := postgres.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
		if err != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
		a.pool = pool
		if err := postgres.Migrate(ctx, pool); err != nil {
			return nil, fmt.Errorf("migrações: %w", err)
		}
		pc := &postgres.Consents{DB: pool}
		consents, sessions, vault = pc, &postgres.Sessions{DB: pool}, &postgres.Vault{DB: pool, Cipher: cipher, Log: log}
		ready = pool.Ping
		lockPool, err := postgres.OpenLockPool(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("postgres (locks): %w", err)
		}
		a.lockPool = lockPool
		lock = &postgres.RefreshLock{DB: lockPool}
		stat := func(p *pgxpool.Pool) func() observability.PoolStat {
			return func() observability.PoolStat {
				s := p.Stat()
				return observability.PoolStat{Acquired: s.AcquiredConns(), Idle: s.IdleConns(), Total: s.TotalConns(),
					Max: s.MaxConns(), AcquireWait: s.AcquireDuration(), EmptyAcquires: s.EmptyAcquireCount()}
			}
		}
		a.Metrics.Registry.MustRegister(observability.PoolCollector{Pools: map[string]func() observability.PoolStat{
			"main": stat(pool), "locks": stat(lockPool),
		}})
		if cfg.DBGauges {
			a.Metrics.Registry.MustRegister(consentGauge{repo: pc, log: log})
		}
	} else {
		log.Warn("DATABASE_URL vazia: consentimentos em memória (somem ao reiniciar)")
		consents, sessions, vault = memory.NewConsents(), memory.NewSessions(), memory.NewVault()
	}

	// ---- URLs ----
	internalBase := "http://127.0.0.1" + portOf(cfg.HTTPAddr, opt.HTTPListener)
	selfJWKS := internalBase + "/.well-known/jwks.json"

	// ---- banco simulado embutido ----
	var mockPublic http.Handler
	directoryURL := cfg.DirectoryURL
	if cfg.Mock == "embedded" {
		ln := opt.MockMTLSListener
		if ln == nil {
			if ln, err = net.Listen("tcp", cfg.MockMTLSAddr); err != nil {
				return nil, fmt.Errorf("mock mTLS: %w", err)
			}
		}
		a.mtlsLn = ln
		mtlsBase := "https://localhost" + portOf("", ln)
		ms, err := mock.New(mock.Config{
			IssuerBaseURL:       internalBase + "/mock",
			FrontChannelBaseURL: cfg.PublicURL + "/mock",
			MTLSBaseURL:         mtlsBase,
			Clients: map[string]mock.ClientRegistration{cfg.ClientID: {
				JWKSURI: selfJWKS, RedirectURIs: []string{cfg.RedirectURI}, CNPJ: pki.OFCICNPJ,
			}},
			Metrics: a.Metrics, Log: log.With("component", "mock"), Now: opt.Clock,
		})
		if err != nil {
			return nil, err
		}
		a.Mock = ms
		mockPublic = http.StripPrefix("/mock", ms.PublicHandler())
		serverCert, err := pki.LoadKeyPair(files.ServerCert(), files.ServerKey())
		if err != nil {
			return nil, err
		}
		a.mtlsSrv = &http.Server{
			Handler:           ms.MTLSHandler(),
			ReadHeaderTimeout: 5 * time.Second,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCert},
				ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
			},
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		}
		if directoryURL == "" {
			directoryURL = internalBase + "/mock/directory"
		}
	}

	// ---- Open Finance (cliente FAPI) ----
	client, err := ofb.NewClient(ofb.Config{
		ClientID: cfg.ClientID, RedirectURI: cfg.RedirectURI, Certificate: clientCert, RootCAs: roots,
		SigningKey: signing, ConnectTimeout: cfg.ConnectTimeout, ReadTimeout: cfg.ReadTimeout,
		Clock: opt.Clock, Metrics: a.Metrics, Log: log,
	})
	if err != nil {
		return nil, err
	}
	a.Directory = &ofb.Directory{
		URL: directoryURL, HTTP: &http.Client{Timeout: 5 * time.Second}, Log: log,
		OnLoad: func(n int) { a.Metrics.DirectoryInstitutions.Set(float64(n)) },
	}
	tokens := &ofb.ConsentTokens{C: client, Vault: vault, Lock: lock}
	a.Client, a.Tokens, a.RefreshLock = client, tokens, lock
	tracer := observability.NewTracer() // sem exportador configurado, o provider global do OTel é no-op
	audit := log.With("logger", "ofci.audit")
	a.Consents = &app.ConsentContext{
		Directory: a.Directory, Gateway: &ofb.ConsentGateway{C: client, Tokens: tokens},
		Consents: consents, Sessions: sessions, Vault: vault,
		Events: observability.ConsentEvents{M: a.Metrics, Audit: audit},
		Clock:  opt.Clock, Tracer: tracer,
	}
	a.Portfolio = &app.Portfolio{
		Ctx: a.Consents, Gateway: &ofb.InvestmentsGateway{C: client, Tokens: tokens},
		Events: observability.InvestmentEvents{M: a.Metrics, Audit: audit},
	}

	a.Handler = httpapi.New(httpapi.Deps{
		Consents: a.Consents, Portfolio: a.Portfolio, Signing: signing, Metrics: a.Metrics, Log: log, Ready: ready,
		JobsToken: cfg.JobsToken, MetricsUser: cfg.MetricsUser, MetricsPass: cfg.MetricsPass, SyncBatch: cfg.SyncBatch,
	}, func(mux *http.ServeMux) {
		if mockPublic != nil {
			mux.Handle("/mock/", mockPublic)
		}
	})
	ok = true
	return a, nil
}

// Start sobe o back-channel mTLS do mock e as rotinas de fundo (Diretório e, se ligado, o job de ciclo de vida).
// Deve ser chamado depois que o servidor HTTP principal já está aceitando conexões.
func (a *App) Start(ctx context.Context) {
	if a.mtlsSrv != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			if err := a.mtlsSrv.ServeTLS(a.mtlsLn, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.Log.Error("mock mTLS parou", "error", err)
			}
		}()
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.Directory.Run(ctx, a.Cfg.DirectoryEvery) }()
	if a.Cfg.SyncInterval > 0 {
		a.wg.Add(1)
		go func() { defer a.wg.Done(); a.syncLoop(ctx) }()
	} else {
		a.Log.Info("job de ciclo de vida interno desligado: use POST /internal/jobs/sync num cron externo")
	}
}

func (a *App) syncLoop(ctx context.Context) {
	t := time.NewTicker(a.Cfg.SyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			res, err := a.Consents.SyncConsents(ctx, a.Cfg.SyncBatch)
			if err != nil {
				a.Log.WarnContext(ctx, "job de ciclo de vida falhou", "error", err)
				continue
			}
			a.Metrics.SyncFailures.Add(float64(res.Failed))
			if res.Changed > 0 || res.Failed > 0 {
				a.Log.InfoContext(ctx, "job de ciclo de vida", "checked", res.Checked, "changed", res.Changed, "failed", res.Failed)
			}
		}
	}
}

// OnShutdown registra uma função de encerramento (ex.: flush do OpenTelemetry).
func (a *App) OnShutdown(f func(context.Context) error) { a.shutdown = append(a.shutdown, f) }

// Close encerra o mock, espera as goroutines (o ctx de Start já deve ter sido cancelado) e fecha o pool.
func (a *App) Close(ctx context.Context) {
	if a.mtlsSrv != nil {
		_ = a.mtlsSrv.Shutdown(ctx)
	} else if a.mtlsLn != nil {
		_ = a.mtlsLn.Close()
	}
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	for _, f := range a.shutdown {
		_ = f(ctx)
	}
	if a.pool != nil {
		a.pool.Close()
	}
	if a.lockPool != nil {
		a.lockPool.Close()
	}
}

func portOf(addr string, ln net.Listener) string {
	if ln != nil {
		addr = ln.Addr().String()
	}
	return addr[strings.LastIndex(addr, ":"):]
}

// consentGauge expõe ofci_consents{institution,status} lendo o banco a cada scrape. Opcional (OFCI_DB_GAUGES):
// com Postgres serverless, cada scrape acordaria o banco e consumiria horas de computação do free tier.
type consentGauge struct {
	repo *postgres.Consents
	log  *slog.Logger
}

var consentsDesc = prometheus.NewDesc("ofci_consents", "Consentimentos por instituição e situação", []string{"institution", "status"}, nil)

func (g consentGauge) Describe(ch chan<- *prometheus.Desc) { ch <- consentsDesc }

func (g consentGauge) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	counts, err := g.repo.CountByInstitutionAndStatus(ctx)
	if err != nil {
		g.log.Warn("gauge de consentimentos indisponível", "error", err)
		return
	}
	for k, v := range counts {
		ch <- prometheus.MustNewConstMetric(consentsDesc, prometheus.GaugeValue, float64(v), k[0], k[1])
	}
}
