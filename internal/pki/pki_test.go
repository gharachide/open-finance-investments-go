package pki

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"testing"
)

func load(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGeraCadeiaComCNPJNoOtherName(t *testing.T) {
	files, err := Generate(t.TempDir(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := LoadCertPool(files.CACert())
	if err != nil {
		t.Fatal(err)
	}
	client := load(t, files.ClientCert())
	if _, err := client.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("certificado do OFCI não valida na AC: %v", err)
	}
	if cnpj, ok := CNPJ(client); !ok || cnpj != OFCICNPJ {
		t.Fatalf("CNPJ = %q, %v", cnpj, ok)
	}
	if cnpj, _ := CNPJ(load(t, files.IntruderCert())); cnpj != IntruderCNPJ {
		t.Fatalf("CNPJ do intruso = %q", cnpj)
	}
	if _, ok := CNPJ(load(t, files.ServerCert())); ok {
		t.Fatal("certificado de servidor não tem CNPJ")
	}
	if client.Subject.SerialNumber != OFCICNPJ || len(client.DNSNames) != 1 || client.DNSNames[0] != "ofci.dev" {
		t.Fatalf("subject/SAN inesperados: %v %v", client.Subject, client.DNSNames)
	}
	if a, b := Thumbprint(client), Thumbprint(load(t, files.IntruderCert())); a == b || len(a) != 43 {
		t.Fatalf("thumbprints: %s %s", a, b)
	}
}

func TestIdempotente(t *testing.T) {
	dir := t.TempDir()
	f, _ := Generate(dir, nil, false)
	before, _ := os.ReadFile(f.CACert())
	Generate(dir, nil, false)
	after, _ := os.ReadFile(f.CACert())
	if string(before) != string(after) {
		t.Fatal("não deveria regerar")
	}
}
