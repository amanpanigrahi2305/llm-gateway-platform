package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/providers"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/telemetry"
)

func attrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	m := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[kv.Key] = kv.Value
	}
	return m
}

// A request makes a server span (continuing the caller's trace) with a client
// span per provider attempt; the log line carries the trace ID; no span holds
// prompt or answer text.
func TestRequestIsTraced(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTracerProvider(prevTP); otel.SetTextMapPropagator(prevProp) })

	fp := &fakeProvider{resp: &providers.ChatResponse{Content: "the secret answer", FinishReason: "stop",
		Usage: &providers.Usage{PromptTokens: 7, CompletionTokens: 3}}}
	a := newTestAPI(t, fp)
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"fast","messages":[{"role":"user","content":"my secret prompt"}]}`))
	req.Header.Set("Authorization", "Bearer "+devKey)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	rr := httptest.NewRecorder()
	a.h.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}

	var server, client sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		switch s.SpanKind() {
		case trace.SpanKindServer:
			server = s
		case trace.SpanKindClient:
			client = s
		}
	}
	if server == nil || client == nil {
		t.Fatalf("want a server and a client span, got %d spans", len(sr.Ended()))
	}
	if server.Name() != "chat fast" || server.SpanContext().TraceID().String() != traceID {
		t.Errorf("server span %q in trace %s; want \"chat fast\" in the caller's trace", server.Name(), server.SpanContext().TraceID())
	}
	if client.Name() != "chat model-x" || client.Parent().SpanID() != server.SpanContext().SpanID() {
		t.Errorf("client span %q must be a child of the server span", client.Name())
	}
	sa, ca := attrs(server), attrs(client)
	if sa[telemetry.GenAIRequestModel].AsString() != "fast" || sa[telemetry.GenAIInputTokens].AsInt64() != 7 ||
		sa[telemetry.GenAIOutputTokens].AsInt64() != 3 || sa[telemetry.HTTPStatus].AsInt64() != 200 {
		t.Errorf("server span attributes = %v", sa)
	}
	if ca[telemetry.GenAIProvider].AsString() != "fake" || ca[telemetry.GenAIRequestModel].AsString() != "model-x" ||
		ca[telemetry.GenAIOperation].AsString() != "chat" {
		t.Errorf("client span attributes = %v", ca)
	}
	for _, s := range sr.Ended() {
		for _, kv := range s.Attributes() {
			if v := kv.Value.String(); strings.Contains(v, "secret") {
				t.Errorf("span %q attribute %s holds prompt or answer text: %q", s.Name(), kv.Key, v)
			}
		}
	}
	if got := a.lastRecord(t)["trace_id"]; got != traceID {
		t.Errorf("log line trace_id = %v, want %s", got, traceID)
	}
}
