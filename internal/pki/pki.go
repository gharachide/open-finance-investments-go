// Package pki gera uma PKI de desenvolvimento que imita a cadeia ICP-Brasil do Open Finance Brasil e
// oferece os utilitários de certificado usados dos dois lados (OFCI e transmissoras simuladas).
//
// Só para desenvolvimento e testes: em produção os certificados vêm de uma AC credenciada.
package pki

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

var (
	// OIDCNPJ é o OID do CNPJ da pessoa jurídica no SubjectAltName (DOC-ICP-04).
	OIDCNPJ = asn1.ObjectIdentifier{2, 16, 76, 1, 3, 3}
	// OIDOrganizationIdentifier (X.520) carrega o id da organização no Diretório.
	OIDOrganizationIdentifier = asn1.ObjectIdentifier{2, 5, 4, 97}
	oidUID                    = asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 1}
	oidSAN                    = asn1.ObjectIdentifier{2, 5, 29, 17}
)

const (
	OFCICNPJ     = "12345678000195"
	IntruderCNPJ = "98765432000198"
)

// Files são os caminhos dos PEMs gerados.
type Files struct{ Dir string }

func (f Files) CACert() string       { return filepath.Join(f.Dir, "ca.crt") }
func (f Files) ServerCert() string   { return filepath.Join(f.Dir, "mock-server.crt") }
func (f Files) ServerKey() string    { return filepath.Join(f.Dir, "mock-server.key") }
func (f Files) ClientCert() string   { return filepath.Join(f.Dir, "ofci-client.crt") }
func (f Files) ClientKey() string    { return filepath.Join(f.Dir, "ofci-client.key") }
func (f Files) IntruderCert() string { return filepath.Join(f.Dir, "intruder-client.crt") }
func (f Files) IntruderKey() string  { return filepath.Join(f.Dir, "intruder-client.key") }

func (f Files) all() []string {
	return []string{f.CACert(), f.ServerCert(), f.ServerKey(), f.ClientCert(), f.ClientKey(), f.IntruderCert(), f.IntruderKey()}
}

func (f Files) Exist() bool {
	for _, p := range f.all() {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

// Generate cria a AC raiz e os certificados em dir. Idempotente: se já existirem, não faz nada (a menos de force).
func Generate(dir string, serverNames []string, force bool) (Files, error) {
	files := Files{dir}
	if files.Exist() && !force {
		return files, nil
	}
	if len(serverNames) == 0 {
		serverNames = []string{"localhost", "mock-transmitter"}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return files, err
	}
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return files, err
	}
	caName := pkix.Name{
		Country: []string{"BR"}, Organization: []string{"OFCI Dev PKI (somente teste)"},
		OrganizationalUnit: []string{"Somente desenvolvimento - simula a ICP-Brasil"}, CommonName: "AC Raiz OFCI Dev",
	}
	caTpl := &x509.Certificate{
		SerialNumber: serial(), Subject: caName, NotBefore: time.Now().Add(-5 * time.Minute),
		NotAfter: time.Now().AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return files, err
	}
	ca, _ := x509.ParseCertificate(caDER)

	serverKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	serverTpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{Country: []string{"BR"}, Organization: []string{"Transmissoras simuladas"}, CommonName: serverNames[0]},
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: time.Now().AddDate(0, 0, 825), BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    serverNames, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTpl, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		return files, err
	}
	clientDER, clientKey, err := clientCertificate("OFCI DEV - CERTIFICADO DE TESTE", OFCICNPJ, "ofci", ca, caKey)
	if err != nil {
		return files, err
	}
	intruderDER, intruderKey, err := clientCertificate("EMPRESA INTRUSA LTDA", IntruderCNPJ, "intruso", ca, caKey)
	if err != nil {
		return files, err
	}
	writes := []struct {
		path string
		typ  string
		der  []byte
	}{
		{files.CACert(), "CERTIFICATE", caDER},
		{files.ServerCert(), "CERTIFICATE", serverDER}, {files.ServerKey(), "PRIVATE KEY", pkcs8(serverKey)},
		{files.ClientCert(), "CERTIFICATE", clientDER}, {files.ClientKey(), "PRIVATE KEY", pkcs8(clientKey)},
		{files.IntruderCert(), "CERTIFICATE", intruderDER}, {files.IntruderKey(), "PRIVATE KEY", pkcs8(intruderKey)},
	}
	for _, w := range writes {
		if err := os.WriteFile(w.path, pem.EncodeToMemory(&pem.Block{Type: w.typ, Bytes: w.der}), 0o600); err != nil {
			return files, err
		}
	}
	return files, nil
}

// clientCertificate gera um certificado de cliente no formato BRCAC, com o CNPJ no otherName 2.16.76.1.3.3.
func clientCertificate(company, cnpj, softwareID string, ca *x509.Certificate, caKey *rsa.PrivateKey) ([]byte, *rsa.PrivateKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	san, err := marshalSAN(cnpj, softwareID+".dev")
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject: pkix.Name{
			Country: []string{"BR"}, Organization: []string{company}, SerialNumber: cnpj, CommonName: softwareID + ".dev",
			ExtraNames: []pkix.AttributeTypeAndValue{
				{Type: OIDOrganizationIdentifier, Value: "OFBBR-" + uuid.NewMD5(uuid.Nil, []byte(cnpj)).String()},
				{Type: oidUID, Value: softwareID + "-software-statement"},
			},
		},
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: time.Now().AddDate(1, 0, 0), BasicConstraintsValid: true,
		KeyUsage:        x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		ExtraExtensions: []pkix.Extension{{Id: oidSAN, Value: san}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	return der, key, err
}

// otherName ::= SEQUENCE { type-id OID, value [0] EXPLICIT ANY }
type otherName struct {
	TypeID asn1.ObjectIdentifier
	Value  asn1.RawValue // [0] EXPLICIT, montado e lido à mão
}

func marshalSAN(cnpj, dnsName string) ([]byte, error) {
	utf8, err := asn1.MarshalWithParams(cnpj, "utf8")
	if err != nil {
		return nil, err
	}
	on, err := asn1.Marshal(otherName{TypeID: OIDCNPJ, Value: asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: utf8}})
	if err != nil {
		return nil, err
	}
	// [0] IMPLICIT no lugar da tag SEQUENCE do otherName
	var seq asn1.RawValue
	if _, err := asn1.Unmarshal(on, &seq); err != nil {
		return nil, err
	}
	names := []asn1.RawValue{
		{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: seq.Bytes},
		{Class: asn1.ClassContextSpecific, Tag: 2, Bytes: []byte(dnsName)},
	}
	return asn1.Marshal(names)
}

// CNPJ lê o CNPJ do titular no otherName 2.16.76.1.3.3 do SubjectAltName (padrão ICP-Brasil).
// O pacote x509 do Go não interpreta otherName, por isso o parse ASN.1 é feito aqui.
func CNPJ(cert *x509.Certificate) (string, bool) {
	for _, ext := range cert.Extensions {
		if !ext.Id.Equal(oidSAN) {
			continue
		}
		var names []asn1.RawValue
		if _, err := asn1.Unmarshal(ext.Value, &names); err != nil {
			return "", false
		}
		for _, n := range names {
			if n.Class != asn1.ClassContextSpecific || n.Tag != 0 {
				continue
			}
			var on otherName
			// reconstrói como SEQUENCE para o Unmarshal
			full, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: n.Bytes})
			if err != nil {
				continue
			}
			if _, err := asn1.Unmarshal(full, &on); err != nil || !on.TypeID.Equal(OIDCNPJ) ||
				on.Value.Class != asn1.ClassContextSpecific || on.Value.Tag != 0 {
				continue
			}
			var s string
			if _, err := asn1.Unmarshal(on.Value.Bytes, &s); err == nil {
				return s, true
			}
			var raw []byte // OCTET STRING, usado por algumas ACs
			if _, err := asn1.Unmarshal(on.Value.Bytes, &raw); err == nil {
				return string(raw), true
			}
		}
	}
	return "", false
}

// Thumbprint é o x5t#S256 (RFC 8705, seção 3.1): SHA-256 do DER do certificado em base64url.
// É o valor da claim cnf do access token, que amarra o token ao certificado.
func Thumbprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// LoadCertPool lê os certificados de AC de um PEM.
func LoadCertPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("nenhum certificado em %s", path)
	}
	return pool, nil
}

// LoadKeyPair lê certificado e chave e devolve também o certificado já interpretado.
func LoadKeyPair(certPath, keyPath string) (tls.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return pair, err
	}
	if pair.Leaf == nil {
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	}
	return pair, err
}

// ErrNoCertificate: a conexão não apresentou certificado de cliente.
var ErrNoCertificate = errors.New("certificado de cliente ausente")

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func pkcs8(k *rsa.PrivateKey) []byte {
	b, _ := x509.MarshalPKCS8PrivateKey(k)
	return b
}
