package telemetry

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestLogHandlerAddsTraceIDs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(LogHandler{slog.NewJSONHandler(&buf, nil)})
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(t.Context(), "op")
	log.InfoContext(ctx, "inside a span")
	span.End()
	log.Info("outside a span")

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	var in, out map[string]any
	_ = json.Unmarshal(lines[0], &in)
	_ = json.Unmarshal(lines[1], &out)
	if in["trace_id"] != span.SpanContext().TraceID().String() || in["span_id"] != span.SpanContext().SpanID().String() {
		t.Errorf("log line in a span = %v; want its trace_id and span_id", in)
	}
	if _, ok := out["trace_id"]; ok {
		t.Errorf("log line outside a span has a trace_id: %v", out)
	}
}

func TestLogHandlerKeepsWrapperWithAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(LogHandler{slog.NewJSONHandler(&buf, nil)}).With("component", "x")
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(t.Context(), "op")
	log.InfoContext(ctx, "hi")
	span.End()
	var m map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &m)
	if m["trace_id"] == nil || m["component"] != "x" {
		t.Errorf("log line = %v; want trace_id and component", m)
	}
}
