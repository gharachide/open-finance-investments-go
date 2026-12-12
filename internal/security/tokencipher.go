// Package security cifra tokens em repouso e cuida das chaves de assinatura do OFCI.
package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

const (
	keyBytes = 32 // AES-256
	ivBytes  = 12 // nonce GCM de 96 bits
	tagBytes = 16 // tag de 128 bits
)

// ErrMissingKey é devolvido em produção quando OFCI_TOKEN_ENCRYPTION_KEY não está definida.
var ErrMissingKey = errors.New("OFCI_TOKEN_ENCRYPTION_KEY é obrigatória em produção (AES-256 em Base64, 32 bytes)")

// TokenCipher cifra tokens em repouso com AES-256-GCM: um vazamento do banco não expõe tokens capazes
// de ler dados financeiros. Port fiel da correção do TokenCipher.kt:
//
//   - a chave vem de OFCI_TOKEN_ENCRYPTION_KEY (Base64, exatamente 32 bytes) e nunca fica no código;
//   - chave inválida derruba a inicialização (falha cedo, em vez de cifrar com chave errada);
//   - sem chave, em desenvolvimento, usa uma chave aleatória por processo e avisa no log
//     (tokens gravados antes de um restart deixam de ser legíveis: basta autorizar de novo).
//
// Além do Kotlin: em produção (requireKey=true) a ausência da chave é erro, não aviso.
//
// Formato: Base64(IV(12) || ciphertext || tag(16)), idêntico ao "AES/GCM/NoPadding" do JCA, então o
// serviço Go lê os tokens que o serviço Kotlin gravou com a mesma chave (teste de compatibilidade incluso).
type TokenCipher struct {
	aead cipher.AEAD
}

// NewTokenCipher valida a chave. encodedKey vazio gera chave efêmera, a menos que requireKey seja true.
func NewTokenCipher(encodedKey string, requireKey bool, log *slog.Logger) (*TokenCipher, error) {
	encodedKey = strings.TrimSpace(encodedKey)
	var key []byte
	if encodedKey == "" {
		if requireKey {
			return nil, ErrMissingKey
		}
		key = make([]byte, keyBytes)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if log != nil {
			log.Warn("OFCI_TOKEN_ENCRYPTION_KEY não definida: usando chave aleatória (só para desenvolvimento)")
		}
	} else {
		var err error
		key, err = base64.StdEncoding.DecodeString(encodedKey)
		if err != nil || len(key) != keyBytes {
			return nil, fmt.Errorf("OFCI_TOKEN_ENCRYPTION_KEY deve ser uma chave AES-256 em Base64 (32 bytes)")
		}
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &TokenCipher{aead: aead}, nil
}

// Encrypt usa um IV aleatório novo a cada chamada (nunca reutilizar IV com a mesma chave no GCM).
func (c *TokenCipher) Encrypt(plain string) (string, error) {
	iv := make([]byte, ivBytes, ivBytes+len(plain)+tagBytes)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(c.aead.Seal(iv, iv, []byte(plain), nil)), nil
}

// Decrypt falha se o texto foi alterado ou cifrado com outra chave (a tag do GCM não confere).
func (c *TokenCipher) Decrypt(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("token cifrado malformado: %w", err)
	}
	if len(raw) < ivBytes+tagBytes {
		return "", errors.New("token cifrado curto demais")
	}
	plain, err := c.aead.Open(nil, raw[:ivBytes], raw[ivBytes:], nil)
	if err != nil {
		return "", errors.New("não foi possível decifrar o token (chave diferente ou dado adulterado)")
	}
	return string(plain), nil
}
