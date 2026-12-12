package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := FromEnv(env(map[string]string{"PORT": "9000"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":9000" || c.PublicURL != "http://localhost:9000" || c.RedirectURI != "http://localhost:9000/api/v1/consents/callback" {
		t.Fatalf("%+v", c)
	}
	if c.SyncInterval != 60*time.Second || c.Mock != "embedded" || c.DatabaseURL != "" {
		t.Fatalf("%+v", c)
	}
}

func TestSyncCanBeDisabled(t *testing.T) {
	c, err := FromEnv(env(map[string]string{"OFCI_SYNC_INTERVAL": "0"}))
	if err != nil || c.SyncInterval != 0 {
		t.Fatal(c.SyncInterval, err)
	}
}

func TestProductionRequiresSecrets(t *testing.T) {
	_, err := FromEnv(env(map[string]string{"OFCI_ENV": "production"}))
	if err == nil {
		t.Fatal("esperava erro")
	}
	for _, k := range []string{"OFCI_TOKEN_ENCRYPTION_KEY", "OFCI_SIGNING_KEY", "DATABASE_URL", "OFCI_JOBS_TOKEN"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("erro não cita %s: %v", k, err)
		}
	}
}
