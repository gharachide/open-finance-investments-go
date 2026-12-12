// Package auth guarda o estado das jornadas de autorização (PKCE, state, nonce) e os tokens emitidos pelas transmissoras.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// PKCE (RFC 7636). O FAPI-BR exige code_challenge_method=S256: o verifier fica no OFCI e só o hash vai na autorização.
type PKCE struct{ CodeVerifier string }

func NewPKCE(verifier string) (PKCE, error) {
	if n := len(verifier); n < 43 || n > 128 {
		return PKCE{}, errors.New("code_verifier deve ter entre 43 e 128 caracteres")
	}
	return PKCE{verifier}, nil
}

func GeneratePKCE() PKCE { return PKCE{RandomToken(64)} }

func (p PKCE) Challenge() string { return S256(p.CodeVerifier) }
func (p PKCE) Method() string    { return "S256" }

// S256 é BASE64URL(SHA256(ascii(v))).
func S256(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Purpose diz qual jornada trata o retorno. Este serviço só conduz DATA_SHARING; a coluna existe para
// manter o esquema compatível com o banco do projeto Kotlin (que também tem RECURRING_PAYMENT).
type Purpose string

const (
	DataSharing      Purpose = "DATA_SHARING"
	RecurringPayment Purpose = "RECURRING_PAYMENT"
)

// SessionTTL é o tempo de vida de uma jornada de autorização.
const SessionTTL = 10 * time.Minute

// Session liga o `state` que volta no redirect ao consentimento e guarda segredos que nunca saem do OFCI.
type Session struct {
	State         string
	Nonce         string
	PKCE          PKCE
	ConsentID     shared.ConsentID
	InstitutionID shared.InstitutionID
	CreatedAt     time.Time
	Purpose       Purpose
}

func StartSession(consentID shared.ConsentID, inst shared.InstitutionID, now time.Time) Session {
	return Session{
		State: RandomToken(32), Nonce: RandomToken(32), PKCE: GeneratePKCE(),
		ConsentID: consentID, InstitutionID: inst, CreatedAt: now, Purpose: DataSharing,
	}
}

func (s Session) ExpiresAt() time.Time         { return s.CreatedAt.Add(SessionTTL) }
func (s Session) IsExpired(now time.Time) bool { return now.After(s.ExpiresAt()) }

// TokenSet são os tokens emitidos pela transmissora para um consentimento.
type TokenSet struct {
	AccessToken  string
	RefreshToken string // vazio se não houver
	ExpiresAt    time.Time
	Scope        string
}

// IsExpired considera uma folga de 30 s.
func (t TokenSet) IsExpired(now time.Time) bool {
	return !now.Add(30 * time.Second).Before(t.ExpiresAt)
}

// String e GoString nunca imprimem os tokens.
func (t TokenSet) String() string {
	return fmt.Sprintf("TokenSet(accessToken=***, refreshToken=***, expiresAt=%s, scope=%s)", t.ExpiresAt.Format(time.RFC3339), t.Scope)
}
func (t TokenSet) GoString() string { return t.String() }

// RandomToken gera n caracteres base64url a partir de n bytes aleatórios (como o randomToken do Kotlin).
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)[:n]
}
