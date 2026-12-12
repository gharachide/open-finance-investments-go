package security

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
)

// SigningKey é a chave RSA com que o OFCI assina client_assertion e request objects (PS256). A pública vai
// em /.well-known/jwks.json, o jwks_uri registrado no Diretório.
type SigningKey struct {
	Private *rsa.PrivateKey
	KeyID   string
}

// LoadSigningKey lê a chave de pemPath ou do PEM em pemInline. Sem nenhum dos dois gera uma efêmera
// (só desenvolvimento), a menos que required seja true.
func LoadSigningKey(pemPath, pemInline string, required bool, log *slog.Logger) (*SigningKey, error) {
	data := []byte(pemInline)
	if pemPath != "" {
		b, err := os.ReadFile(pemPath)
		if err != nil {
			return nil, fmt.Errorf("lendo chave de assinatura: %w", err)
		}
		data = b
	}
	if len(data) == 0 {
		if required {
			return nil, errors.New("OFCI_SIGNING_KEY_PATH ou OFCI_SIGNING_KEY_PEM é obrigatória em produção")
		}
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		if log != nil {
			log.Warn("Nenhuma chave de assinatura configurada: usando chave efêmera (apenas para desenvolvimento)")
		}
		return &SigningKey{Private: k, KeyID: "ofci-" + uuid.NewString()}, nil
	}
	k, err := ParseRSAPrivateKey(data)
	if err != nil {
		return nil, err
	}
	jwk := jose.JSONWebKey{Key: &k.PublicKey}
	thumb, err := jwk.Thumbprint(cryptoSHA256)
	if err != nil {
		return nil, err
	}
	return &SigningKey{Private: k, KeyID: b64url(thumb)}, nil
}

// PublicJWKS devolve o JWKS público.
func (k *SigningKey) PublicJWKS() jose.JSONWebKeySet {
	return jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &k.Private.PublicKey, KeyID: k.KeyID, Algorithm: string(jose.PS256), Use: "sig"}}}
}

// ParseRSAPrivateKey aceita PKCS#8 ou PKCS#1 em PEM.
func ParseRSAPrivateKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("chave privada: PEM inválido")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("chave privada não é RSA")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}
