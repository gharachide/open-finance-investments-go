package shared

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestCPFValidos(t *testing.T) {
	for _, raw := range []string{"529.982.247-25", "52998224725", "111.444.777-35"} {
		if !ValidCPF(raw) {
			t.Errorf("%s deveria ser válido", raw)
		}
	}
}

func TestCPFInvalidos(t *testing.T) {
	for _, raw := range []string{"529.982.247-24", "111.111.111-11", "123", "", "abc.def.ghi-jk"} {
		if ValidCPF(raw) {
			t.Errorf("%s deveria ser inválido", raw)
		}
		if _, err := ParseCPF(raw); err == nil {
			t.Errorf("ParseCPF(%q) deveria falhar", raw)
		}
	}
}

func TestCPFNuncaVazaNoTextoNemNoLog(t *testing.T) {
	cpf := MustCPF("529.982.247-25")
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "cpf", cpf, "struct", struct{ C CPF }{cpf})
	for _, s := range []string{cpf.String(), fmt.Sprintf("%v %+v %#v %s", cpf, cpf, cpf, cpf), buf.String()} {
		if strings.Contains(s, "52998224725") {
			t.Fatalf("CPF completo vazou: %s", s)
		}
	}
	if cpf.Masked() != "***.982.247-**" || cpf.Value() != "52998224725" {
		t.Fatalf("masked=%s value=%s", cpf.Masked(), cpf.Value())
	}
}
