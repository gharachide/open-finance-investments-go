package bootstrap_test

// Confere o dashboard do Grafana (deploy/grafana/ofci-investments-go.json) e as regras de alerta
// (deploy/grafana/alerts.yml) contra o /metrics REAL do serviço depois da suíte ponta a ponta: toda métrica,
// todo rótulo e todo valor de rótulo comparado com "=" precisam existir. Pega o tipo de erro que só aparece
// em produção (painel vazio porque o rótulo se chama route e não uri, alerta que nunca dispara).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
)

// series: métrica → rótulo → valores vistos.
type series map[string]map[string]map[string]bool

func scrape(base string) (series, error) {
	res, err := http.Get(base + "/metrics")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	out := series{}
	line := regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? `)
	label := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		m := line.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if out[m[1]] == nil {
			out[m[1]] = map[string]map[string]bool{}
		}
		for _, l := range label.FindAllStringSubmatch(m[2], -1) {
			if out[m[1]][l[1]] == nil {
				out[m[1]][l[1]] = map[string]bool{}
			}
			out[m[1]][l[1]][l[2]] = true
		}
	}
	return out, sc.Err()
}

// queries lê as expressões PromQL do dashboard e das regras de alerta.
func queries() (map[string]string, error) {
	out := map[string]string{}
	raw, err := os.ReadFile("../../deploy/grafana/ofci-investments-go.json")
	if err != nil {
		return nil, err
	}
	var dash struct {
		Panels []struct {
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dash); err != nil {
		return nil, err
	}
	for _, p := range dash.Panels {
		for i, t := range p.Targets {
			if t.Expr != "" {
				out[fmt.Sprintf("painel %q #%d", p.Title, i)] = t.Expr
			}
		}
	}
	f, err := os.Open("../../deploy/grafana/alerts.yml")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	lines := strings.Split(string(b), "\n")
	alert := ""
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "- alert:") {
			alert = strings.TrimSpace(strings.TrimPrefix(l, "- alert:"))
		}
		if !strings.HasPrefix(l, "expr:") {
			continue
		}
		expr := strings.TrimSpace(strings.TrimPrefix(l, "expr:"))
		if expr == "|" {
			indent := len(lines[i+1]) - len(strings.TrimLeft(lines[i+1], " "))
			var block []string
			for i+1 < len(lines) && (strings.TrimSpace(lines[i+1]) == "" || len(lines[i+1])-len(strings.TrimLeft(lines[i+1], " ")) >= indent) {
				i++
				block = append(block, lines[i])
			}
			expr = strings.Join(block, "\n")
		}
		out["alerta "+alert] = expr
	}
	return out, nil
}

var (
	reString   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	reMatchers = regexp.MustCompile(`\{([^}]*)\}`)
	reMatcher  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"((?:[^"\\]|\\.)*)"`)
	reBy       = regexp.MustCompile(`\b(?:by|without|on|ignoring)\s*\(([^)]*)\)`)
	reIdent    = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
	keywords   = map[string]bool{"by": true, "without": true, "and": true, "or": true, "unless": true, "on": true,
		"ignoring": true, "group_left": true, "group_right": true, "bool": true, "offset": true, "inf": true, "nan": true}
	// existem fora do /metrics do serviço
	external = map[string]bool{"up": true}
)

type selector struct {
	metric   string
	matchers [][3]string
}

// parse extrai seletores (métrica + matchers) e rótulos de agrupamento de uma expressão PromQL simples.
func parse(expr string) (sels []selector, grouping []string) {
	for _, m := range reBy.FindAllStringSubmatch(expr, -1) {
		for _, l := range strings.Split(m[1], ",") {
			if l = strings.TrimSpace(l); l != "" {
				grouping = append(grouping, l)
			}
		}
	}
	expr = reBy.ReplaceAllString(expr, " ")
	// troca cada {..} por um marcador numerado para associar os matchers à métrica anterior
	var groups [][][3]string
	expr = reMatchers.ReplaceAllStringFunc(expr, func(s string) string {
		var ms [][3]string
		for _, m := range reMatcher.FindAllStringSubmatch(s, -1) {
			ms = append(ms, [3]string{m[1], m[2], m[3]})
		}
		groups = append(groups, ms)
		return fmt.Sprintf(" #%d ", len(groups)-1)
	})
	expr = regexp.MustCompile(`\[[^\]]*\]`).ReplaceAllString(expr, " ") // janelas [5m], depois dos matchers ("[45]..")
	expr = reString.ReplaceAllString(expr, " ")
	toks := regexp.MustCompile(`#\d+|[a-zA-Z_:][a-zA-Z0-9_:]*\s*\(?|\d+(?:\.\d+)?(?:e\d+)?`).FindAllString(expr, -1)
	for i, t := range toks {
		t = strings.TrimSpace(t)
		if strings.HasSuffix(t, "(") || keywords[strings.ToLower(t)] || !reIdent.MatchString(t) || regexp.MustCompile(`^\d`).MatchString(t) {
			continue
		}
		if strings.HasPrefix(t, "#") {
			continue
		}
		s := selector{metric: t}
		if i+1 < len(toks) && strings.HasPrefix(toks[i+1], "#") {
			var n int
			fmt.Sscanf(toks[i+1], "#%d", &n)
			s.matchers = groups[n]
		}
		sels = append(sels, s)
	}
	return sels, grouping
}

// checkObservability devolve as divergências entre dashboard/alertas e o /metrics.
func checkObservability(base string, withDB bool) ([]string, error) {
	got, err := scrape(base)
	if err != nil {
		return nil, err
	}
	qs, err := queries()
	if err != nil {
		return nil, err
	}
	if len(qs) < 50 {
		return nil, fmt.Errorf("só %d consultas encontradas: o formato do dashboard mudou?", len(qs))
	}
	var problems []string
	for where, expr := range qs {
		sels, grouping := parse(expr)
		if len(sels) == 0 {
			problems = append(problems, where+": nenhuma métrica reconhecida em "+expr)
			continue
		}
		labelsInExpr := map[string]bool{"le": true, "job": true, "instance": true}
		for _, s := range sels {
			if external[s.metric] {
				continue
			}
			if !withDB && (strings.HasPrefix(s.metric, "ofci_db_pool_") || s.metric == "ofci_consents") {
				continue // só existem com Postgres (e OFCI_DB_GAUGES)
			}
			labels, ok := got[s.metric]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: métrica %s não existe no /metrics", where, s.metric))
				continue
			}
			for l := range labels {
				labelsInExpr[l] = true
			}
			for _, m := range s.matchers {
				vals, ok := labels[m[0]]
				switch {
				case !ok && m[0] != "job":
					problems = append(problems, fmt.Sprintf("%s: %s não tem o rótulo %q", where, s.metric, m[0]))
				case ok && m[1] == "=" && !vals[m[2]]:
					problems = append(problems, fmt.Sprintf("%s: %s{%s=%q} nunca apareceu (valores vistos: %v)", where, s.metric, m[0], m[2], keys(vals)))
				case ok && (m[1] == "=~" || m[1] == "!~"):
					// regex costuma mirar condições de erro (5xx, falhas) que um teste feliz não produz:
					// só a sintaxe é conferida
					if _, err := regexp.Compile("^(?:" + m[2] + ")$"); err != nil {
						problems = append(problems, fmt.Sprintf("%s: regex inválida %q", where, m[2]))
					}
				}
			}
		}
		for _, g := range grouping {
			if !labelsInExpr[g] && withDBOrNotPool(sels, withDB) {
				problems = append(problems, fmt.Sprintf("%s: agrupa por %q, que nenhuma métrica da expressão tem", where, g))
			}
		}
	}
	sort.Strings(problems)
	return problems, nil
}

func withDBOrNotPool(sels []selector, withDB bool) bool {
	if withDB {
		return true
	}
	for _, s := range sels {
		if strings.HasPrefix(s.metric, "ofci_db_pool_") || s.metric == "ofci_consents" {
			return false
		}
	}
	return true
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = append(out[:8], "...")
	}
	return out
}
