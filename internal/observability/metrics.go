// Package observability concentra métricas (Prometheus), traces (OpenTelemetry) e logs estruturados (slog).
// Os nomes das métricas são os mesmos do projeto Kotlin (ofci_*), então dashboards e alertas continuam valendo.
package observability

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel/trace"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/consent"
)

// Metrics agrupa os coletores. Nada de CPF, valor ou id de usuário em rótulo (cardinalidade e LGPD).
type Metrics struct {
	Registry                 *prometheus.Registry
	HTTPRequests             *prometheus.HistogramVec
	TransmitterCalls         *prometheus.HistogramVec
	ConsentTransitions       *prometheus.CounterVec
	ConsentTimeToAuthorise   *prometheus.HistogramVec
	InvestmentConsolidations *prometheus.CounterVec
	InvestmentSources        *prometheus.CounterVec
	InvestmentAlerts         *prometheus.CounterVec
	InvestmentPositions      prometheus.Histogram
	SyncFailures             prometheus.Counter
	DirectoryInstitutions    prometheus.Gauge
	FAPIRejections           *prometheus.CounterVec // usado pelo banco simulado
	TokenRefreshes           *prometheus.CounterVec
	TokenRefreshLockWait     prometheus.Histogram
}

var latencyBuckets = []float64{.025, .05, .1, .25, .5, 1, 2, 5}

func NewMetrics() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m := &Metrics{
		Registry: r,
		HTTPRequests: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "http_server_requests_seconds", Help: "Requisições HTTP recebidas", Buckets: latencyBuckets,
		}, []string{"method", "route", "status"}),
		TransmitterCalls: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "ofci_transmitter_calls_seconds", Help: "Chamadas às transmissoras (mTLS)", Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2, 5},
		}, []string{"institution", "api", "outcome"}),
		ConsentTransitions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ofci_consent_transitions_total", Help: "Transições da máquina de estados do consentimento",
		}, []string{"institution", "event", "to", "reason", "rejected_by"}),
		ConsentTimeToAuthorise: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "ofci_consent_time_to_authorise_seconds", Help: "Tempo entre criar e autorizar", Buckets: []float64{1, 2.5, 5, 10, 15, 20, 30, 60, 120, 300, 900, 3600},
		}, []string{"institution"}),
		InvestmentConsolidations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ofci_investments_consolidations_total", Help: "Consolidações da carteira por resultado",
		}, []string{"outcome"}),
		InvestmentSources: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ofci_investments_sources_total", Help: "Situação de cada instituição nas consolidações",
		}, []string{"institution", "status"}),
		InvestmentAlerts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ofci_investments_alerts_total", Help: "Alertas de risco encontrados",
		}, []string{"kind", "severity"}),
		InvestmentPositions: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "ofci_investments_positions", Help: "Posições por consolidação", Buckets: []float64{0, 1, 5, 10, 20, 50, 100},
		}),
		SyncFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "ofci_consent_sync_failures_total", Help: "Falhas ao sincronizar consentimentos com a transmissora",
		}),
		DirectoryInstitutions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "ofci_directory_institutions", Help: "Instituições conhecidas pelo Diretório",
		}),
		FAPIRejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mock_fapi_rejections_total", Help: "Requisições recusadas por segurança no banco simulado",
		}, []string{"bank", "reason"}),
		TokenRefreshes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ofci_token_refreshes_total",
			Help: "Renovações de token por resultado: renewed (esta réplica renovou), reused (outra já tinha renovado), rejected, error",
		}, []string{"institution", "outcome"}),
		TokenRefreshLockWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "ofci_token_refresh_lock_wait_seconds", Help: "Espera pelo lock distribuído da renovação de token",
			Buckets: []float64{.001, .005, .025, .1, .25, .5, 1, 2.5, 5, 10},
		}),
	}
	r.MustRegister(m.HTTPRequests, m.TransmitterCalls, m.ConsentTransitions, m.ConsentTimeToAuthorise,
		m.InvestmentConsolidations, m.InvestmentSources, m.InvestmentAlerts, m.InvestmentPositions,
		m.SyncFailures, m.DirectoryInstitutions, m.FAPIRejections, m.TokenRefreshes, m.TokenRefreshLockWait)
	return m
}

// ConsentEvents transforma cada transição em métrica e linha de auditoria.
type ConsentEvents struct {
	M     *Metrics
	Audit *slog.Logger
}

func (e ConsentEvents) Transitioned(ctx context.Context, c consent.Consent, t consent.Transition) {
	reason, by := "", ""
	if t.Rejection != nil {
		reason, by = string(t.Rejection.Reason), string(t.Rejection.RejectedBy)
	}
	e.M.ConsentTransitions.WithLabelValues(string(c.InstitutionID), string(t.Event), string(t.To), reason, by).Inc()
	if t.Event == consent.EventAuthorised {
		if d := c.TimeToAuthorise(); d != nil {
			e.M.ConsentTimeToAuthorise.WithLabelValues(string(c.InstitutionID)).Observe(d.Seconds())
		}
	}
	attrs := []any{"consent_id", c.ID.String(), "owner", c.Owner, "institution", c.InstitutionID,
		"event", t.Event, "from", t.From, "to", t.To, "sequence", t.Sequence}
	if t.Rejection != nil {
		attrs = append(attrs, "reason", t.Rejection.Reason, "rejected_by", t.Rejection.RejectedBy)
	}
	e.Audit.InfoContext(ctx, "transição de consentimento", attrs...)
}

// InvestmentEvents registra cada consolidação.
type InvestmentEvents struct {
	M     *Metrics
	Audit *slog.Logger
}

func (e InvestmentEvents) Consolidated(ctx context.Context, r app.PortfolioResult) {
	outcome := r.Outcome()
	e.M.InvestmentConsolidations.WithLabelValues(outcome).Inc()
	for _, s := range r.Sources {
		e.M.InvestmentSources.WithLabelValues(string(s.InstitutionID), string(s.Status)).Inc()
	}
	kinds := make([]string, 0, len(r.Analysis.Alerts))
	for _, a := range r.Analysis.Alerts {
		e.M.InvestmentAlerts.WithLabelValues(string(a.Kind), string(a.Kind.Severity())).Inc()
		kinds = append(kinds, string(a.Kind))
	}
	e.M.InvestmentPositions.Observe(float64(len(r.Analysis.Positions)))
	e.Audit.InfoContext(ctx, "carteira consolidada", "institutions", len(r.Sources), "positions", len(r.Analysis.Positions),
		"outcome", outcome, "alerts", kinds)
}

// ObserveTransmitter registra a duração de uma chamada à transmissora, com o trace_id da chamada como exemplar.
func (m *Metrics) ObserveTransmitter(ctx context.Context, institution, api, outcome string, d time.Duration) {
	ObserveWithTrace(ctx, m.TransmitterCalls.WithLabelValues(institution, api, outcome), d.Seconds())
}

// ObserveHTTP registra uma requisição recebida, com o trace_id da requisição como exemplar.
func (m *Metrics) ObserveHTTP(ctx context.Context, method, route string, status int, d time.Duration) {
	ObserveWithTrace(ctx, m.HTTPRequests.WithLabelValues(method, route, strconv.Itoa(status)), d.Seconds())
}

// ObserveWithTrace anexa o trace_id do span corrente como exemplar (OpenMetrics), para o Grafana ir do ponto no
// gráfico direto ao trace no Tempo. Só anexa quando o span está sendo gravado e amostrado, ou seja, quando o
// trace vai de fato para o backend: sem exportador configurado, nenhum exemplar aponta para um trace inexistente.
// Deve ser chamado antes de span.End() (depois do End o span deixa de estar "recording").
func ObserveWithTrace(ctx context.Context, o prometheus.Observer, v float64) {
	span := trace.SpanFromContext(ctx)
	sc := span.SpanContext()
	if eo, ok := o.(prometheus.ExemplarObserver); ok && sc.IsValid() && sc.IsSampled() && span.IsRecording() {
		eo.ObserveWithExemplar(v, prometheus.Labels{"trace_id": sc.TraceID().String(), "span_id": sc.SpanID().String()})
		return
	}
	o.Observe(v)
}

// PoolCollector expõe o estado dos pools do pgx sem consultar o banco (não acorda o Postgres serverless):
// ofci_db_pool_connections{pool, state} e ofci_db_pool_acquire_wait_seconds_total{pool}.
type PoolCollector struct {
	Pools map[string]func() PoolStat
}

// PoolStat é o subconjunto de pgxpool.Stat usado (mantém este pacote sem depender do pgx).
type PoolStat struct {
	Acquired, Idle, Total, Max int32
	AcquireWait                time.Duration
	EmptyAcquires              int64
}

var (
	poolConnsDesc = prometheus.NewDesc("ofci_db_pool_connections", "Conexões do pool por estado", []string{"pool", "state"}, nil)
	poolWaitDesc  = prometheus.NewDesc("ofci_db_pool_acquire_wait_seconds_total", "Tempo total esperando conexão do pool", []string{"pool"}, nil)
	poolEmptyDesc = prometheus.NewDesc("ofci_db_pool_empty_acquires_total", "Pedidos de conexão que encontraram o pool vazio", []string{"pool"}, nil)
)

func (c PoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- poolConnsDesc
	ch <- poolWaitDesc
	ch <- poolEmptyDesc
}

func (c PoolCollector) Collect(ch chan<- prometheus.Metric) {
	for name, stat := range c.Pools {
		s := stat()
		for state, v := range map[string]int32{"acquired": s.Acquired, "idle": s.Idle, "total": s.Total, "max": s.Max} {
			ch <- prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(v), name, state)
		}
		ch <- prometheus.MustNewConstMetric(poolWaitDesc, prometheus.CounterValue, s.AcquireWait.Seconds(), name)
		ch <- prometheus.MustNewConstMetric(poolEmptyDesc, prometheus.CounterValue, float64(s.EmptyAcquires), name)
	}
}
