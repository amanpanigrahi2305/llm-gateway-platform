package metrics

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/limits"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/router"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/usage"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestObserveRequest(t *testing.T) {
	m := New("test", []string{"fast"})
	m.ObserveRequest(usage.Record{
		Alias: "fast", Provider: "mock-a", Model: "mock-1", Status: 200, KeyID: "k1",
		PromptTokens: 10, CompletionTokens: 5, CostUSD: 0.001, Attempts: 2, Failovers: 1,
		Upstream: 90 * time.Millisecond,
	}, 100*time.Millisecond)

	if v := testutil.ToFloat64(m.requests.WithLabelValues("fast", "mock-a", "200", "false")); v != 1 {
		t.Errorf("requests = %v, want 1", v)
	}
	if v := testutil.ToFloat64(m.tokens.WithLabelValues("mock-a", "mock-1", "input")); v != 10 {
		t.Errorf("input tokens = %v", v)
	}
	if v := testutil.ToFloat64(m.tokens.WithLabelValues("mock-a", "mock-1", "output")); v != 5 {
		t.Errorf("output tokens = %v", v)
	}
	if v := testutil.ToFloat64(m.cost.WithLabelValues("k1", "mock-a", "mock-1")); !near(v, 0.001) {
		t.Errorf("cost = %v", v)
	}
	if v := testutil.ToFloat64(m.attempts.WithLabelValues("fast")); v != 2 {
		t.Errorf("attempts = %v", v)
	}
	if v := testutil.ToFloat64(m.failovers.WithLabelValues("fast")); v != 1 {
		t.Errorf("failovers = %v", v)
	}
	// overhead = 100 ms total - 90 ms inside the provider = 10 ms
	if n := testutil.CollectAndCount(m.overhead); n != 1 {
		t.Fatalf("overhead series = %d", n)
	}
	body := scrape(t, m)
	if !strings.Contains(body, `llm_gateway_overhead_seconds_sum{stream="false"} 0.01`) {
		t.Errorf("overhead sum not 0.01 s:\n%s", grep(body, "overhead_seconds_sum"))
	}
}

func TestUnknownAliasBecomesOther(t *testing.T) {
	m := New("test", []string{"fast"})
	m.ObserveRequest(usage.Record{Alias: "made-up-by-a-client", Status: 404}, time.Millisecond)
	if v := testutil.ToFloat64(m.requests.WithLabelValues("other", "", "404", "false")); v != 1 {
		t.Errorf("unknown alias must be counted as other, got %v", v)
	}
}

func TestRefusedRequestHasNoLatencySample(t *testing.T) {
	m := New("test", []string{"fast"})
	m.ObserveRequest(usage.Record{Alias: "fast", Status: 401}, time.Millisecond)
	if n := testutil.CollectAndCount(m.duration); n != 0 {
		t.Errorf("a request refused before any provider must not add a latency sample (got %d series)", n)
	}
}

func TestTTFTOnlyForStreams(t *testing.T) {
	m := New("test", []string{"fast"})
	m.ObserveRequest(usage.Record{Alias: "fast", Provider: "p", Status: 200, Stream: true, TTFTMS: 250}, time.Second)
	m.ObserveRequest(usage.Record{Alias: "fast", Provider: "p", Status: 200, TTFTMS: 0}, time.Second)
	if !strings.Contains(scrape(t, m), `llm_gateway_time_to_first_token_seconds_sum{alias="fast",provider="p"} 0.25`) {
		t.Error("TTFT of the stream (0.25 s) missing")
	}
}

func TestBreakerAndBudgetAndCache(t *testing.T) {
	m := New("test", nil)
	m.BreakerStates(map[string]router.State{"mock-a": router.Closed})
	m.BreakerChanged("mock-a", router.Closed, router.Open)
	if v := testutil.ToFloat64(m.breaker.WithLabelValues("mock-a")); v != 2 {
		t.Errorf("open breaker = %v, want 2", v)
	}
	if v := testutil.ToFloat64(m.breakerMoves.WithLabelValues("mock-a", "open")); v != 1 {
		t.Errorf("transitions = %v", v)
	}
	m.Budget("k1", &limits.Spent{Day: 4, DayLimit: 5})
	if s, l := testutil.ToFloat64(m.budgetSpent.WithLabelValues("k1", "day")), testutil.ToFloat64(m.budgetLimit.WithLabelValues("k1", "day")); s != 4 || l != 5 {
		t.Errorf("budget = %v of %v", s, l)
	}
	m.CacheLookup(true)
	m.CacheLookup(false)
	m.CacheLookup(false)
	if h, mi := testutil.ToFloat64(m.cache.WithLabelValues("hit")), testutil.ToFloat64(m.cache.WithLabelValues("miss")); h != 1 || mi != 2 {
		t.Errorf("cache hit %v miss %v", h, mi)
	}
	m.Attempt("mock-a", 40*time.Millisecond, "temporary")
	m.Attempt("mock-b", 60*time.Millisecond, "ok")
	if v := testutil.ToFloat64(m.upstream.WithLabelValues("mock-a", "temporary")); v != 1 {
		t.Errorf("upstream temporary = %v", v)
	}
	m.Limited("k1", limits.ReasonDaily)
	if v := testutil.ToFloat64(m.limited.WithLabelValues("k1", limits.ReasonDaily)); v != 1 {
		t.Errorf("limited = %v", v)
	}
}

func TestScrapeTimeFunctions(t *testing.T) {
	m := New("test", nil)
	down := true
	m.LimitStore(func() bool { return down })
	m.Ledger(func() usage.LedgerStats { return usage.LedgerStats{Written: 7, Dropped: 2} })
	body := scrape(t, m)
	for _, want := range []string{"llm_gateway_limit_store_up 0", `llm_gateway_ledger_records_total{result="written"} 7`,
		`llm_gateway_ledger_records_total{result="dropped"} 2`, `llm_gateway_build_info{version="test"} 1`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	down = false
	if !strings.Contains(scrape(t, m), "llm_gateway_limit_store_up 1") {
		t.Error("limit_store_up must follow the store at scrape time")
	}
}

func TestNilMetricsIsSafe(t *testing.T) {
	var m *Metrics
	m.ObserveRequest(usage.Record{Status: 200}, time.Second)
	m.CacheLookup(true)
	m.Limited("k", "r")
	m.Budget("k", &limits.Spent{DayLimit: 1})
	m.BreakerStates(nil)
	m.BreakerChanged("p", router.Closed, router.Open)
	m.LimitStore(func() bool { return false })
	m.Ledger(func() usage.LedgerStats { return usage.LedgerStats{} })
	h := m.InFlight(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/metrics", nil))
	if rr.Code != http.StatusNotFound {
		t.Errorf("nil metrics handler = %d, want 404", rr.Code)
	}
}

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func grep(body, s string) string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		if strings.Contains(l, s) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
