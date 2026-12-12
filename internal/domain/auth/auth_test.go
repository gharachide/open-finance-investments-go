package auth

import (
	"testing"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

func TestPKCEExemploDaRFC7636(t *testing.T) {
	p, err := NewPKCE("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if err != nil {
		t.Fatal(err)
	}
	if p.Challenge() != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" || p.Method() != "S256" {
		t.Fatalf("challenge = %s", p.Challenge())
	}
	if _, err := NewPKCE("curto"); err == nil {
		t.Fatal("verifier curto deveria falhar")
	}
}

func TestSegredosDiferentesACadaSessao(t *testing.T) {
	now := time.Now()
	a := StartSession(shared.NewConsentID(), "banco-a", now)
	b := StartSession(shared.NewConsentID(), "banco-a", now)
	if a.State == b.State || a.PKCE.CodeVerifier == b.PKCE.CodeVerifier || len(a.PKCE.CodeVerifier) != 64 {
		t.Fatal("segredos repetidos ou de tamanho errado")
	}
	if !a.IsExpired(now.Add(601 * time.Second)) {
		t.Fatal("deveria expirar em 10 minutos")
	}
}

func TestTokenSetNaoImprimeTokens(t *testing.T) {
	ts := TokenSet{AccessToken: "segredo-a", RefreshToken: "segredo-r", ExpiresAt: time.Now(), Scope: "openid"}
	if s := ts.String(); contains(s, "segredo") {
		t.Fatal(s)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
