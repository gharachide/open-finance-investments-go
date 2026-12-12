package observability

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func exemplarOf(t *testing.T, h prometheus.Histogram) *dto.Exemplar {
	t.Helper()
	var m dto.Metric
	if err := h.Write(&m); err != nil {
		t.Fatal(err)
	}
	for _, b := range m.GetHistogram().GetBucket() {
		if b.GetExemplar() != nil {
			return b.GetExemplar()
		}
	}
	return nil
}

func label(e *dto.Exemplar, name string) string {
	for _, l := range e.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func TestExemplarCarriesTheRecordingSpan(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "h", Buckets: []float64{1}})
	ObserveWithTrace(ctx, h, 0.5)
	span.End()
	e := exemplarOf(t, h)
	if e == nil {
		t.Fatal("sem exemplar")
	}
	if label(e, "trace_id") != span.SpanContext().TraceID().String() || label(e, "span_id") != span.SpanContext().SpanID().String() {
		t.Fatalf("exemplar %v não aponta para o span", e)
	}
	if e.GetValue() != 0.5 {
		t.Fatalf("valor %v", e.GetValue())
	}
}

// Sem trace exportado não há exemplar: o link no Grafana levaria a um trace que não existe.
func TestNoExemplarWithoutARecordingSpan(t *testing.T) {
	cases := map[string]context.Context{"sem span": context.Background()}

	// trace propagado de fora (traceparent) mas sem SDK: span não gravado
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled})
	cases["só propagado"] = trace.ContextWithSpanContext(context.Background(), sc)

	// span não amostrado
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()
	cases["não amostrado"] = ctx

	// span já encerrado
	tp2 := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	ctx2, span2 := tp2.Tracer("t").Start(context.Background(), "op")
	span2.End()
	cases["encerrado"] = ctx2

	for name, ctx := range cases {
		h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "h", Buckets: []float64{1}})
		ObserveWithTrace(ctx, h, 0.5)
		if e := exemplarOf(t, h); e != nil {
			t.Errorf("%s: exemplar inesperado %v", name, e)
		}
		var m dto.Metric
		_ = h.Write(&m)
		if m.GetHistogram().GetSampleCount() != 1 {
			t.Errorf("%s: observação perdida", name)
		}
	}
}
