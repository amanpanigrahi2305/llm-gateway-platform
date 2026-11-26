// Package telemetry sets up OpenTelemetry tracing and puts trace IDs in logs.
//
// Spans use the OpenTelemetry GenAI semantic-convention attribute names where
// they fit (gen_ai.*), and llm_gateway.* for the gateway's own facts. Spans
// never carry prompt or answer text, not even upstream error messages (they can
// echo the prompt): only models, token counts, statuses and timings.
package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// GenAI semantic-convention attribute names (OpenTelemetry, development status).
const (
	GenAIOperation     = "gen_ai.operation.name"
	GenAIProvider      = "gen_ai.provider.name"
	GenAIRequestModel  = "gen_ai.request.model"
	GenAIResponseModel = "gen_ai.response.model"
	GenAIMaxTokens     = "gen_ai.request.max_tokens"
	GenAITemperature   = "gen_ai.request.temperature"
	GenAIInputTokens   = "gen_ai.usage.input_tokens"
	GenAIOutputTokens  = "gen_ai.usage.output_tokens"
	ErrorType          = "error.type"
	HTTPStatus         = "http.response.status_code"
)

// Setup installs a global tracer provider that sends spans over OTLP/HTTP to
// the endpoint in the standard OTEL_EXPORTER_OTLP_ENDPOINT (or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) variable, and the W3C trace-context
// propagator. sampleRatio keeps that share of new traces (incoming sampled
// traces are always kept). The returned function flushes and stops it.
func Setup(ctx context.Context, version string, sampleRatio float64) (func(context.Context) error, error) {
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", "llm-gateway"),
		attribute.String("service.version", version),
	))
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(sampleRatio))),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, nil
}

// LogHandler adds trace_id and span_id to every record logged with a context
// that holds a span, so a log line leads to its trace.
type LogHandler struct{ slog.Handler }

// Handle adds the IDs, then passes the record on.
func (h LogHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs keeps the wrapper.
func (h LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return LogHandler{h.Handler.WithAttrs(attrs)}
}

// WithGroup keeps the wrapper.
func (h LogHandler) WithGroup(name string) slog.Handler { return LogHandler{h.Handler.WithGroup(name)} }
