// Comando ofci: um binário estático com quatro subcomandos.
//
//	ofci serve    (padrão) API + banco simulado embutido (OFCI_MOCK=embedded)
//	ofci mock     só o banco simulado, em processo separado (público :8081, mTLS :8443)
//	ofci migrate  aplica as migrações e sai (útil como "release command")
//	ofci pki      gera a PKI de desenvolvimento em $PKI_DIR
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/adapter/postgres"
	"github.com/gharachide/open-finance-investments-go/internal/bootstrap"
	"github.com/gharachide/open-finance-investments-go/internal/config"
	"github.com/gharachide/open-finance-investments-go/internal/mock"
	"github.com/gharachide/open-finance-investments-go/internal/observability"
	"github.com/gharachide/open-finance-investments-go/internal/pki"
)

// version é preenchida no build: -ldflags "-X main.version=..."
var version = "dev"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.FromEnv(nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	log := observability.NewLogger(cfg.LogFormat, cfg.LogLevel)
	slog.SetDefault(log)

	switch cmd {
	case "serve":
		err = serve(ctx, cfg, log)
	case "mock":
		err = standaloneMock(ctx, log)
	case "migrate":
		err = migrate(ctx, cfg)
	case "pki":
		_, err = pki.Generate(cfg.PKIDir, []string{"localhost", "mock-transmitter"}, len(os.Args) > 2 && os.Args[2] == "--force")
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("subcomando desconhecido %q (use serve, mock, migrate, pki ou version)", cmd)
	}
	if err != nil {
		log.Error("falha", "error", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	shutdownTracing, err := observability.SetupTracing(ctx, "ofci-api", version)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	a, err := bootstrap.Build(ctx, cfg, log, bootstrap.Options{HTTPListener: ln})
	if err != nil {
		ln.Close()
		return err
	}
	a.OnShutdown(shutdownTracing)
	srv := &http.Server{
		Handler:           a.Handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	bg, cancelBG := context.WithCancel(ctx)
	a.Start(bg)
	log.Info("OFCI no ar", "addr", ln.Addr().String(), "public_url", cfg.PublicURL, "mock", cfg.Mock,
		"database", cfg.DatabaseURL != "", "sync_interval", cfg.SyncInterval.String(), "version", version)

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	log.Info("encerrando")
	cancelBG()
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	a.Close(sctx)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// standaloneMock roda o banco simulado sozinho, como o módulo mock-transmitter do projeto Kotlin
// (útil no docker-compose para separar os processos).
func standaloneMock(ctx context.Context, log *slog.Logger) error {
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	dir := env("PKI_DIR", "certs")
	files, err := pki.Generate(dir, strings.Split(env("MOCK_SERVER_NAMES", "localhost,mock-transmitter"), ","), false)
	if err != nil {
		return err
	}
	publicAddr, mtlsAddr := env("MOCK_PUBLIC_ADDR", ":8081"), env("MOCK_MTLS_ADDR", ":8443")
	publicURL := strings.TrimRight(env("MOCK_PUBLIC_URL", "http://localhost:8081"), "/")
	ms, err := mock.New(mock.Config{
		IssuerBaseURL:       env("MOCK_ISSUER_URL", publicURL),
		FrontChannelBaseURL: publicURL,
		MTLSBaseURL:         strings.TrimRight(env("MOCK_MTLS_URL", "https://localhost:8443"), "/"),
		Clients: map[string]mock.ClientRegistration{env("OFCI_CLIENT_ID", "ofci"): {
			JWKSURI:      env("OFCI_JWKS_URI", "http://localhost:8080/.well-known/jwks.json"),
			RedirectURIs: []string{env("OFCI_REDIRECT_URI", "http://localhost:8080/api/v1/consents/callback")},
			CNPJ:         pki.OFCICNPJ,
		}},
		Metrics: observability.NewMetrics(), Log: log,
	})
	if err != nil {
		return err
	}
	cert, err := pki.LoadKeyPair(files.ServerCert(), files.ServerKey())
	if err != nil {
		return err
	}
	roots, err := pki.LoadCertPool(files.CACert())
	if err != nil {
		return err
	}
	pub := &http.Server{Addr: publicAddr, Handler: ms.PublicHandler(), ReadHeaderTimeout: 5 * time.Second}
	mt := &http.Server{Addr: mtlsAddr, Handler: ms.MTLSHandler(), ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
			ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}}
	errc := make(chan error, 2)
	go func() { errc <- pub.ListenAndServe() }()
	go func() { errc <- mt.ListenAndServeTLS("", "") }()
	log.Info("banco simulado no ar", "public", publicAddr, "mtls", mtlsAddr)
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = pub.Shutdown(sctx)
	_ = mt.Shutdown(sctx)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func migrate(ctx context.Context, cfg config.Config) error {
	if cfg.DatabaseURL == "" {
		return errors.New("DATABASE_URL vazia")
	}
	pool, err := postgres.Open(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	return postgres.Migrate(ctx, pool)
}
