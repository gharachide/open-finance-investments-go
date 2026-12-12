package shared

import (
	"errors"
	"log/slog"
	"strings"
)

// ErrInvalidCPF é devolvido por ParseCPF.
var ErrInvalidCPF = errors.New("CPF inválido")

// CPF é o identificador do titular (`loggedUser.document` nas APIs de consentimento).
// Valida os dígitos verificadores e nunca expõe o número completo em String() nem em logs (LGPD).
type CPF struct{ value string }

// ParseCPF aceita o CPF com ou sem pontuação.
func ParseCPF(raw string) (CPF, error) {
	digits := onlyDigits(raw)
	if !ValidCPF(digits) {
		return CPF{}, ErrInvalidCPF
	}
	return CPF{value: digits}, nil
}

// MustCPF é para testes e fixtures.
func MustCPF(raw string) CPF {
	c, err := ParseCPF(raw)
	if err != nil {
		panic(err)
	}
	return c
}

// Value devolve os 11 dígitos. Use só onde o número completo é necessário (banco de dados, transmissora).
func (c CPF) Value() string { return c.value }

func (c CPF) IsZero() bool { return c.value == "" }

// Masked é a versão segura para logs: ***.456.789-**.
func (c CPF) Masked() string {
	if len(c.value) != 11 {
		return "***"
	}
	return "***." + c.value[3:6] + "." + c.value[6:9] + "-**"
}

func (c CPF) String() string { return c.Masked() }

// LogValue garante que o slog nunca grave o CPF completo, mesmo que alguém logue a struct.
func (c CPF) LogValue() slog.Value { return slog.StringValue(c.Masked()) }

// GoString cobre o %#v.
func (c CPF) GoString() string { return "CPF(" + c.Masked() + ")" }

// ValidCPF confere os dois dígitos verificadores.
func ValidCPF(raw string) bool {
	d := onlyDigits(raw)
	if len(d) != 11 || strings.Count(d, d[:1]) == 11 {
		return false
	}
	n := make([]int, 11)
	for i, r := range d {
		n[i] = int(r - '0')
	}
	return checkDigit(n, 9) == n[9] && checkDigit(n, 10) == n[10]
}

func checkDigit(n []int, length int) int {
	sum := 0
	for i := 0; i < length; i++ {
		sum += n[i] * (length + 1 - i)
	}
	rest := (sum * 10) % 11
	if rest == 10 {
		return 0
	}
	return rest
}

func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
