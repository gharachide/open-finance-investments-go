package security

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const testKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" // bytes 0..31, só para teste

// Gerado pelo mesmo código do TokenCipher.kt (JCA "AES/GCM/NoPadding", IV de 12 bytes na frente).
const fromKotlin = "b/O8URP36kVhYITb5IOwNCO+IEGKHuAQt3eRUTvybNzc8d+UdLx9qqCpX1RTdW0ga3Szxg6BQKj0G6k4pTGv7N2zXT/KFl6uNjVHjpgwAAM="

func TestLeTokenCifradoPeloServicoKotlin(t *testing.T) {
	c, err := NewTokenCipher(testKey, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := c.Decrypt(fromKotlin)
	if err != nil || plain != "eyJhbGciOiJQUzI1NiJ9.token-emitido-pela-transmissora" {
		t.Fatalf("%q %v", plain, err)
	}
}

func TestIdaEVoltaComIVNovoACadaChamada(t *testing.T) {
	c, _ := NewTokenCipher(testKey, true, nil)
	a, _ := c.Encrypt("segredo")
	b, _ := c.Encrypt("segredo")
	if a == b {
		t.Fatal("IV repetido")
	}
	raw, _ := base64.StdEncoding.DecodeString(a)
	if len(raw) != 12+len("segredo")+16 {
		t.Fatalf("formato IV||ct||tag, tamanho %d", len(raw))
	}
	for _, s := range []string{a, b} {
		if p, err := c.Decrypt(s); err != nil || p != "segredo" {
			t.Fatal(p, err)
		}
	}
}

func TestOutraChaveOuAdulteracaoFalham(t *testing.T) {
	c, _ := NewTokenCipher(testKey, true, nil)
	other, _ := NewTokenCipher("", false, nil)
	enc, _ := c.Encrypt("segredo")
	if _, err := other.Decrypt(enc); err == nil {
		t.Fatal("outra chave não pode decifrar")
	}
	raw, _ := base64.StdEncoding.DecodeString(enc)
	raw[len(raw)-1] ^= 1
	if _, err := c.Decrypt(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("adulteração deve ser detectada pela tag")
	}
	if _, err := c.Decrypt("curto"); err == nil {
		t.Fatal("entrada inválida")
	}
}

func TestValidacaoDaChave(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	for _, k := range []string{short, "não-é-base64!", strings.Repeat("A", 10)} {
		if _, err := NewTokenCipher(k, false, nil); err == nil || !strings.Contains(err.Error(), "32 bytes") {
			t.Fatalf("chave %q deveria ser recusada: %v", k, err)
		}
	}
	if _, err := NewTokenCipher("", true, nil); !errors.Is(err, ErrMissingKey) {
		t.Fatal("produção exige chave")
	}
	if _, err := NewTokenCipher("  "+testKey+"\n", true, nil); err != nil {
		t.Fatal("espaços em volta (comum em secrets) são tolerados")
	}
}
