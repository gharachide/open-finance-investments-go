package security

import (
	"crypto"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
)

const cryptoSHA256 = crypto.SHA256

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Claims é um conjunto de claims JWT genérico.
type Claims map[string]any

// SignPS256 assina claims com PS256, `kid` e `typ` informados.
func SignPS256(key *SigningKey, typ string, claims Claims) (string, error) {
	opts := (&jose.SignerOptions{}).WithType(jose.ContentType(typ)).WithHeader("kid", key.KeyID)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.PS256, Key: key.Private}, opts)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return jws.CompactSerialize()
}

// ClientJWTs monta os JWTs que o FAPI-BR exige do cliente, sempre PS256.
type ClientJWTs struct {
	Key      *SigningKey
	ClientID string
	Now      func() time.Time
}

// ClientAssertion é o client_assertion do private_key_jwt (RFC 7523).
func (f ClientJWTs) ClientAssertion(audience string) (string, error) {
	now := f.Now()
	return SignPS256(f.Key, "JWT", Claims{
		"iss": f.ClientID, "sub": f.ClientID, "aud": audience, "jti": uuid.NewString(),
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	})
}

// RequestObject é o request object assinado enviado no PAR.
func (f ClientJWTs) RequestObject(audience string, params map[string]string) (string, error) {
	now := f.Now()
	c := Claims{
		"iss": f.ClientID, "aud": audience, "jti": uuid.NewString(), "nbf": now.Unix(), "iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(), "client_id": f.ClientID,
	}
	for k, v := range params {
		c[k] = v
	}
	return SignPS256(f.Key, "JWT", c)
}

// KeyResolver devolve a chave pública para um `kid` (buscando o JWKS se preciso).
type KeyResolver func(kid string) (any, error)

// VerifyOptions descreve o que conferir num JWT recebido.
type VerifyOptions struct {
	Issuer         string   // obrigatório se não vazio
	Audience       string   // obrigatório se não vazio
	RequiredClaims []string // além de iss/aud
	AllowedTypes   []string // vazio = qualquer; "" na lista aceita typ ausente
	Now            time.Time
	Leeway         time.Duration
}

// ErrInvalidJWT embrulha qualquer falha de verificação.
var ErrInvalidJWT = errors.New("JWT inválido")

// VerifyPS256 confere assinatura PS256, typ, exp/nbf (com folga), iss, aud e claims obrigatórias.
func VerifyPS256(token string, resolve KeyResolver, o VerifyOptions) (Claims, error) {
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.PS256})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJWT, err)
	}
	if len(jws.Signatures) != 1 {
		return nil, fmt.Errorf("%w: esperada uma assinatura", ErrInvalidJWT)
	}
	h := jws.Signatures[0].Header
	if len(o.AllowedTypes) > 0 {
		typ, _ := h.ExtraHeaders[jose.HeaderType].(string)
		if !slices.Contains(o.AllowedTypes, typ) {
			return nil, fmt.Errorf("%w: typ %q não aceito", ErrInvalidJWT, typ)
		}
	}
	key, err := resolve(h.KeyID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJWT, err)
	}
	payload, err := jws.Verify(key)
	if err != nil {
		return nil, fmt.Errorf("%w: assinatura inválida", ErrInvalidJWT)
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("%w: claims malformadas", ErrInvalidJWT)
	}
	if o.Leeway == 0 {
		o.Leeway = time.Minute
	}
	if exp, ok := c.Time("exp"); ok && !o.Now.Before(exp.Add(o.Leeway)) {
		return nil, fmt.Errorf("%w: expirado", ErrInvalidJWT)
	}
	if nbf, ok := c.Time("nbf"); ok && o.Now.Add(o.Leeway).Before(nbf) {
		return nil, fmt.Errorf("%w: ainda não válido", ErrInvalidJWT)
	}
	if o.Issuer != "" && c.String("iss") != o.Issuer {
		return nil, fmt.Errorf("%w: iss inesperado", ErrInvalidJWT)
	}
	if o.Audience != "" && !c.HasAudience(o.Audience) {
		return nil, fmt.Errorf("%w: aud inesperado", ErrInvalidJWT)
	}
	for _, name := range o.RequiredClaims {
		if _, ok := c[name]; !ok {
			return nil, fmt.Errorf("%w: claim %s ausente", ErrInvalidJWT, name)
		}
	}
	return c, nil
}

// UnverifiedClaims lê as claims sem conferir a assinatura (só para descobrir o emissor antes de buscar a chave).
func UnverifiedClaims(token string) (Claims, error) {
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.PS256})
	if err != nil {
		return nil, err
	}
	var c Claims
	if err := json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &c); err != nil {
		return nil, err
	}
	return c, nil
}

func (c Claims) String(name string) string {
	s, _ := c[name].(string)
	return s
}

func (c Claims) Time(name string) (time.Time, bool) {
	switch v := c[name].(type) {
	case float64:
		return time.Unix(int64(v), 0), true
	case json.Number:
		n, err := v.Int64()
		return time.Unix(n, 0), err == nil
	}
	return time.Time{}, false
}

func (c Claims) HasAudience(aud string) bool {
	switch v := c["aud"].(type) {
	case string:
		return v == aud
	case []any:
		for _, a := range v {
			if a == aud {
				return true
			}
		}
	}
	return false
}

// Object lê uma claim objeto (ex.: cnf).
func (c Claims) Object(name string) map[string]any {
	m, _ := c[name].(map[string]any)
	return m
}

// JWKSKeyResolver procura o kid num JWKS.
func JWKSKeyResolver(set jose.JSONWebKeySet) KeyResolver {
	return func(kid string) (any, error) {
		keys := set.Key(kid)
		if len(keys) == 0 {
			return nil, fmt.Errorf("kid %q desconhecido", kid)
		}
		return keys[0].Key, nil
	}
}
