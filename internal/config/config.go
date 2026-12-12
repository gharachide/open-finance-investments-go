// Package config lê a configuração do ambiente (12-factor). Nenhum arquivo obrigatório: tudo tem padrão de demo,
// e OFCI_ENV=production transforma os padrões inseguros em erro de inicialização.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env            string // development | production
	HTTPAddr       string // :8080 (ou :$PORT, como em Koyeb/Cloud Run/Render)
	PublicURL      string // URL que o navegador do usuário enxerga
	DatabaseURL    string // vazio = repositórios em memória
	DBMaxConns     int32
	ClientID       string
	RedirectURI    string
	DirectoryURL   string // vazio + mock embutido = diretório do mock
	DirectoryEvery time.Duration

	TokenEncryptionKey string
	SigningKeyPath     string
	SigningKeyPEM      string
	PKIDir             string

	Mock         string // embedded | off
	MockMTLSAddr string

	SyncInterval time.Duration // 0 desliga o agendador interno (use POST /internal/jobs/sync num cron externo)
	SyncBatch    int
	JobsToken    string
	MetricsUser  string
	MetricsPass  string
	DBGauges     bool

	ConnectTimeout time.Duration
	ReadTimeout    time.Duration

	LogFormat string
	LogLevel  slog.Level
}

func (c Config) Production() bool { return c.Env == "production" }

// FromEnv lê as variáveis. getenv é parâmetro para facilitar testes.
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var errs []string
	str := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	dur := func(k string, def time.Duration) time.Duration {
		v := str(k, "")
		if v == "" {
			return def
		}
		if v == "0" {
			return 0
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", k, err))
		}
		return d
	}
	num := func(k string, def int) int {
		v := str(k, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", k, err))
		}
		return n
	}
	boolean := func(k string) bool { b, _ := strconv.ParseBool(str(k, "false")); return b }

	addr := str("OFCI_HTTP_ADDR", "")
	if addr == "" {
		addr = ":" + str("PORT", "8080")
	}
	port := addr[strings.LastIndex(addr, ":")+1:]
	c := Config{
		Env:                str("OFCI_ENV", "development"),
		HTTPAddr:           addr,
		PublicURL:          strings.TrimRight(str("OFCI_PUBLIC_URL", "http://localhost:"+port), "/"),
		DatabaseURL:        str("DATABASE_URL", ""),
		DBMaxConns:         int32(num("OFCI_DB_MAX_CONNS", 5)),
		ClientID:           str("OFCI_CLIENT_ID", "ofci"),
		DirectoryURL:       str("OFCI_DIRECTORY_URL", ""),
		DirectoryEvery:     dur("OFCI_DIRECTORY_REFRESH", 5*time.Minute),
		TokenEncryptionKey: str("OFCI_TOKEN_ENCRYPTION_KEY", ""),
		SigningKeyPath:     str("OFCI_SIGNING_KEY_PATH", ""),
		SigningKeyPEM:      str("OFCI_SIGNING_KEY_PEM", ""),
		PKIDir:             str("PKI_DIR", "certs"),
		Mock:               str("OFCI_MOCK", "embedded"),
		MockMTLSAddr:       str("MOCK_MTLS_ADDR", "127.0.0.1:8443"),
		SyncInterval:       dur("OFCI_SYNC_INTERVAL", 60*time.Second),
		SyncBatch:          num("OFCI_SYNC_BATCH", 100),
		JobsToken:          str("OFCI_JOBS_TOKEN", ""),
		MetricsUser:        str("OFCI_METRICS_USER", ""),
		MetricsPass:        str("OFCI_METRICS_PASSWORD", ""),
		DBGauges:           boolean("OFCI_DB_GAUGES"),
		ConnectTimeout:     dur("OFCI_TRANSMITTER_CONNECT_TIMEOUT", 2*time.Second),
		ReadTimeout:        dur("OFCI_TRANSMITTER_READ_TIMEOUT", 5*time.Second),
		LogFormat:          str("LOG_FORMAT", "json"),
	}
	c.RedirectURI = str("OFCI_REDIRECT_URI", c.PublicURL+"/api/v1/consents/callback")
	if err := c.LogLevel.UnmarshalText([]byte(str("LOG_LEVEL", "INFO"))); err != nil {
		errs = append(errs, "LOG_LEVEL: "+err.Error())
	}
	if c.Mock != "embedded" && c.Mock != "off" {
		errs = append(errs, "OFCI_MOCK deve ser embedded ou off")
	}
	if c.Mock == "off" && c.DirectoryURL == "" {
		errs = append(errs, "OFCI_DIRECTORY_URL é obrigatória com OFCI_MOCK=off")
	}
	if c.Production() {
		if c.TokenEncryptionKey == "" {
			errs = append(errs, "OFCI_TOKEN_ENCRYPTION_KEY é obrigatória em produção")
		}
		if c.SigningKeyPath == "" && c.SigningKeyPEM == "" {
			errs = append(errs, "OFCI_SIGNING_KEY_PATH ou OFCI_SIGNING_KEY_PEM é obrigatória em produção")
		}
		if c.DatabaseURL == "" {
			errs = append(errs, "DATABASE_URL é obrigatória em produção")
		}
		if c.JobsToken == "" {
			errs = append(errs, "OFCI_JOBS_TOKEN é obrigatório em produção")
		}
	}
	if len(errs) > 0 {
		return c, fmt.Errorf("configuração inválida:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return c, nil
}
