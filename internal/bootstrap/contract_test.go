package bootstrap_test

// Teste de contrato: todo pedido que os testes ponta a ponta fazem à API passa por um RoundTripper que valida
// pedido e resposta contra o openapi.yaml SERVIDO pelo próprio serviço (kin-openapi). Assim:
//   - rota não documentada            → falha (o roteador do contrato não acha a operação);
//   - resposta fora do esquema         → falha (campo com tipo errado, status não documentado, content-type);
//   - pedido fora do contrato aceito   → falha (o serviço deveria ter respondido 4xx);
//   - operação documentada e não usada → falha no fim (cobertura do contrato).

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
)

type contractChecker struct {
	base   string
	doc    *openapi3.T
	router routers.Router
	next   http.RoundTripper

	mu         sync.Mutex
	violations []string
	hits       map[string]bool
}

func init() {
	openapi3filter.RegisterBodyDecoder("text/html", openapi3filter.PlainBodyDecoder)
}

var contractOptions = &openapi3filter.Options{
	IncludeResponseStatus: true,                                  // status não documentado é violação
	AuthenticationFunc:    openapi3filter.NoopAuthenticationFunc, // o teste do 401 manda sem token de propósito
	MultiError:            true,
}

// loadContract baixa o openapi.yaml do serviço em execução (o que o cliente veria), valida o documento e monta o roteador.
func loadContract(base string) (*contractChecker, error) {
	res, err := http.Get(base + "/openapi.yaml")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(raw)
	if err != nil {
		return nil, fmt.Errorf("openapi.yaml ilegível: %w", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		return nil, fmt.Errorf("openapi.yaml inválido: %w", err)
	}
	doc.Servers = openapi3.Servers{{URL: base}}
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		return nil, err
	}
	return &contractChecker{base: base, doc: doc, router: router, next: http.DefaultTransport, hits: map[string]bool{}}, nil
}

func (c *contractChecker) violation(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.violations = append(c.violations, fmt.Sprintf(format, args...))
}

// drain devolve as violações acumuladas desde a última chamada (o helper call() as reporta no teste certo).
func (c *contractChecker) drain() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.violations
	c.violations = nil
	return v
}

func (c *contractChecker) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.String(), c.base) || strings.HasPrefix(req.URL.Path, "/mock/") {
		return c.next.RoundTrip(req) // o banco simulado não faz parte do contrato da API
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	what := req.Method + " " + req.URL.Path
	route, params, err := c.router.FindRoute(req)
	if err != nil {
		c.violation("%s: rota não documentada no openapi.yaml (%v)", what, err)
		return c.next.RoundTrip(req)
	}
	c.mu.Lock()
	c.hits[req.Method+" "+route.Path] = true
	c.mu.Unlock()

	vreq := req.Clone(context.Background())
	vreq.Body = io.NopCloser(bytes.NewReader(body))
	in := &openapi3filter.RequestValidationInput{Request: vreq, PathParams: params, Route: route, Options: contractOptions}
	reqErr := openapi3filter.ValidateRequest(context.Background(), in)

	res, err := c.next.RoundTrip(req)
	if err != nil {
		return res, err
	}
	resBody, _ := io.ReadAll(res.Body)
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(resBody))

	if reqErr != nil && (res.StatusCode < 400 || res.StatusCode >= 500) {
		c.violation("%s: pedido fora do contrato foi aceito com HTTP %d (%v)", what, res.StatusCode, reqErr)
	}
	out := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: in, Status: res.StatusCode, Header: res.Header,
		Body: io.NopCloser(bytes.NewReader(resBody)), Options: contractOptions,
	}
	if err := openapi3filter.ValidateResponse(context.Background(), out); err != nil {
		c.violation("%s: resposta HTTP %d fora do contrato: %v", what, res.StatusCode, err)
	}
	return res, nil
}

// uncovered lista as operações do contrato que nenhum teste exercitou.
func (c *contractChecker) uncovered() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for path, item := range c.doc.Paths.Map() {
		for method := range item.Operations() {
			if !c.hits[method+" "+path] {
				out = append(out, method+" "+path)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Toda rota registrada no roteador (server.go) está no contrato, mesmo que nenhum teste a chame.
func TestEveryRouteIsDocumented(t *testing.T) {
	src, err := os.ReadFile("../adapter/httpapi/server.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?:route|mux\.Handle(?:Func)?)\("([A-Z]+) (/[^"]*)"`)
	found := re.FindAllStringSubmatch(string(src), -1)
	if len(found) < 10 {
		t.Fatalf("só %d rotas encontradas em server.go: o padrão de registro mudou?", len(found))
	}
	for _, m := range found {
		item := contract.doc.Paths.Value(m[2])
		if item == nil || item.GetOperation(m[1]) == nil {
			t.Errorf("rota %s %s não está no openapi.yaml", m[1], m[2])
		}
	}
}
