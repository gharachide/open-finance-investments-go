package observability

import (
	"context"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel/trace"
)

type ctxKey int

const interactionKey ctxKey = 1

// WithInteractionID guarda o x-fapi-interaction-id no contexto, para os logs.
func WithInteractionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, interactionKey, id)
}

func InteractionID(ctx context.Context) string {
	s, _ := ctx.Value(interactionKey).(string)
	return s
}

// contextHandler acrescenta trace_id, span_id e fapi_interaction_id em toda linha de log
// (o equivalente ao padrão de correlação do logback no Kotlin).
type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := InteractionID(ctx); id != "" {
		r.AddAttrs(slog.String("fapi_interaction_id", id))
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h contextHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(a)}
}
func (h contextHandler) WithGroup(n string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(n)}
}

// NewLogger cria o logger JSON (ou texto, para desenvolvimento) com correlação.
func NewLogger(format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewJSONHandler(os.Stdout, opts)
	if format == "text" {
		h = slog.NewTextHandler(os.Stdout, opts)
	}
	return slog.New(contextHandler{h})
}
