// Package metrics exposes the gateway's Prometheus metrics. Every method is
// safe on a nil *Metrics (metrics off, or in tests), so callers never check.
//
// Label values are bounded on purpose: alias only takes configured aliases
// (anything else becomes "other"), provider and model come from the config,
// key_id from the configured keys. A client sending random model names cannot
// create new time series.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/limits"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/router"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/usage"
)

const ns = "llm_gateway"

// Latency buckets in seconds: from cache hits (ms) to long LLM answers (min).
var (
	latencyBuckets  = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}
	ttftBuckets     = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30}
	overheadBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1}
)

// Metrics holds the collectors on their own registry.
type Metrics struct {
	reg     *prometheus.Registry
	aliases map[string]bool

	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	overhead     *prometheus.HistogramVec
	ttft         *prometheus.HistogramVec
	tokens       *prometheus.CounterVec
	cost         *prometheus.CounterVec
	saved        *prometheus.CounterVec
	cache        *prometheus.CounterVec
	limited      *prometheus.CounterVec
	attempts     *prometheus.CounterVec
	failovers    *prometheus.CounterVec
	upstream     *prometheus.CounterVec
	upstreamDur  *prometheus.HistogramVec
	breaker      *prometheus.GaugeVec
	breakerMoves *prometheus.CounterVec
	budgetSpent  *prometheus.GaugeVec
	budgetLimit  *prometheus.GaugeVec
	inFlight     prometheus.Gauge
}

// New registers the gateway metrics plus Go runtime and process metrics.
// aliases are the configured alias names (the only values of the alias label).
func New(version string, aliases []string) *Metrics {
	reg := prometheus.NewRegistry()
	f := func(c prometheus.Collector) { reg.MustRegister(c) }
	m := &Metrics{reg: reg, aliases: make(map[string]bool, len(aliases))}
	for _, a := range aliases {
		m.aliases[a] = true
	}

	f(collectors.NewGoCollector())
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	build := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "build_info",
		Help: "Always 1; the version label is the gateway build.", ConstLabels: prometheus.Labels{"version": version}})
	build.Set(1)
	f(build)

	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "requests_total",
		Help: "Chat requests by alias, serving provider, HTTP status and stream."}, []string{"alias", "provider", "status", "stream"})
	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "request_duration_seconds",
		Help: "Time from request to the end of the answer.", Buckets: latencyBuckets}, []string{"alias", "provider", "stream"})
	m.overhead = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "overhead_seconds",
		Help: "Time spent in the gateway itself: request duration minus time inside provider calls.", Buckets: overheadBuckets},
		[]string{"stream"})
	m.ttft = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "time_to_first_token_seconds",
		Help: "Streams: time from request to the first chunk sent to the client.", Buckets: ttftBuckets}, []string{"alias", "provider"})
	m.tokens = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "tokens_total",
		Help: "Tokens by provider, model and direction (input or output)."}, []string{"provider", "model", "direction"})
	m.cost = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "cost_usd_total",
		Help: "Estimated cost in USD by client key, provider and model (from the price table)."}, []string{"key_id", "provider", "model"})
	m.saved = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "cache_saved_usd_total",
		Help: "USD not spent because the response cache answered, by client key."}, []string{"key_id"})
	m.cache = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "cache_lookups_total",
		Help: "Response cache lookups by result (hit or miss)."}, []string{"result"})
	m.limited = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "rate_limited_total",
		Help: "Requests refused by a rate limit or budget, by client key and reason."}, []string{"key_id", "reason"})
	m.attempts = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "upstream_attempts_total",
		Help: "Provider calls, retries included, by alias."}, []string{"alias"})
	m.failovers = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "failovers_total",
		Help: "Targets passed over before the one that served (or failed last), by alias."}, []string{"alias"})
	m.upstream = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "upstream_requests_total",
		Help: "Provider calls by provider and result: ok, temporary, timeout, target_unusable, request_rejected, client_gone. " +
			"Counts failures that failover hid from clients."}, []string{"provider", "result"})
	m.upstreamDur = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "upstream_duration_seconds",
		Help: "Duration of one provider call (a stream: until its end).", Buckets: latencyBuckets}, []string{"provider"})
	m.breaker = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "circuit_breaker_state",
		Help: "Circuit breaker per provider: 0 closed, 1 half-open, 2 open."}, []string{"provider"})
	m.breakerMoves = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "circuit_breaker_transitions_total",
		Help: "Circuit breaker state changes by provider and new state."}, []string{"provider", "to"})
	m.budgetSpent = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "budget_spent_usd",
		Help: "Spend so far in the current UTC day or month, by client key (as last read from the limit store)."}, []string{"key_id", "period"})
	m.budgetLimit = prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Name: "budget_limit_usd",
		Help: "Budget for the UTC day or month, by client key."}, []string{"key_id", "period"})
	m.inFlight = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "in_flight_requests",
		Help: "Chat requests being served right now."})
	for _, c := range []prometheus.Collector{m.requests, m.duration, m.overhead, m.ttft, m.tokens, m.cost, m.saved,
		m.cache, m.limited, m.attempts, m.failovers, m.upstream, m.upstreamDur, m.breaker, m.breakerMoves,
		m.budgetSpent, m.budgetLimit, m.inFlight} {
		f(c)
	}
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

func (m *Metrics) alias(a string) string {
	if a == "" || m.aliases[a] {
		return a
	}
	return "other"
}

// ObserveRequest records one finished chat request. elapsed is its full
// duration (the record's LatencyMS is rounded to milliseconds).
func (m *Metrics) ObserveRequest(rec usage.Record, elapsed time.Duration) {
	if m == nil {
		return
	}
	alias, stream := m.alias(rec.Alias), strconv.FormatBool(rec.Stream)
	m.requests.WithLabelValues(alias, rec.Provider, strconv.Itoa(rec.Status), stream).Inc()
	if rec.Provider == "" && !rec.CacheHit {
		return // refused before any provider was tried (auth, bad request, limits)
	}
	m.duration.WithLabelValues(alias, rec.Provider, stream).Observe(elapsed.Seconds())
	if rec.Status == http.StatusOK {
		m.overhead.WithLabelValues(stream).Observe(max(elapsed-rec.Upstream, 0).Seconds())
	}
	if rec.Stream && rec.TTFTMS > 0 {
		m.ttft.WithLabelValues(alias, rec.Provider).Observe(float64(rec.TTFTMS) / 1000)
	}
	if rec.PromptTokens > 0 {
		m.tokens.WithLabelValues(rec.Provider, rec.Model, "input").Add(float64(rec.PromptTokens))
	}
	if rec.CompletionTokens > 0 {
		m.tokens.WithLabelValues(rec.Provider, rec.Model, "output").Add(float64(rec.CompletionTokens))
	}
	if rec.CostUSD > 0 {
		m.cost.WithLabelValues(rec.KeyID, rec.Provider, rec.Model).Add(rec.CostUSD)
	}
	if rec.SavedUSD > 0 {
		m.saved.WithLabelValues(rec.KeyID).Add(rec.SavedUSD)
	}
	if rec.Attempts > 0 {
		m.attempts.WithLabelValues(alias).Add(float64(rec.Attempts))
	}
	if rec.Failovers > 0 {
		m.failovers.WithLabelValues(alias).Add(float64(rec.Failovers))
	}
}

// Attempt is the router's OnAttempt hook: one provider call and its result.
func (m *Metrics) Attempt(provider string, d time.Duration, result string) {
	if m == nil {
		return
	}
	m.upstream.WithLabelValues(provider, result).Inc()
	m.upstreamDur.WithLabelValues(provider).Observe(d.Seconds())
}

// CacheLookup counts one response cache lookup.
func (m *Metrics) CacheLookup(hit bool) {
	if m == nil {
		return
	}
	if hit {
		m.cache.WithLabelValues("hit").Inc()
	} else {
		m.cache.WithLabelValues("miss").Inc()
	}
}

// Limited counts a request refused by a rate limit or budget.
func (m *Metrics) Limited(keyID, reason string) {
	if m == nil {
		return
	}
	m.limited.WithLabelValues(keyID, reason).Inc()
}

// Budget records a key's spend and budgets, as read by the limiter.
func (m *Metrics) Budget(keyID string, s *limits.Spent) {
	if m == nil || s == nil {
		return
	}
	if s.DayLimit > 0 {
		m.budgetSpent.WithLabelValues(keyID, "day").Set(s.Day)
		m.budgetLimit.WithLabelValues(keyID, "day").Set(s.DayLimit)
	}
	if s.MonthLimit > 0 {
		m.budgetSpent.WithLabelValues(keyID, "month").Set(s.Month)
		m.budgetLimit.WithLabelValues(keyID, "month").Set(s.MonthLimit)
	}
}

func stateValue(s router.State) float64 {
	switch s {
	case router.HalfOpen:
		return 1
	case router.Open:
		return 2
	default:
		return 0
	}
}

// BreakerStates sets the starting state of every provider's breaker, so each
// provider has a series before its first state change.
func (m *Metrics) BreakerStates(states map[string]router.State) {
	if m == nil {
		return
	}
	for p, s := range states {
		m.breaker.WithLabelValues(p).Set(stateValue(s))
	}
}

// BreakerChanged is the router's OnBreakerChange hook.
func (m *Metrics) BreakerChanged(provider string, _, to router.State) {
	if m == nil {
		return
	}
	m.breaker.WithLabelValues(provider).Set(stateValue(to))
	m.breakerMoves.WithLabelValues(provider, to.String()).Inc()
}

// LimitStore reports the limit store's health, read at scrape time:
// llm_gateway_limit_store_up is 1 while Redis answers, 0 while it is down.
func (m *Metrics) LimitStore(down func() bool) {
	if m == nil {
		return
	}
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: ns, Name: "limit_store_up",
		Help: "1 while the rate-limit store (Redis) answers, 0 while it is down."}, func() float64 {
		if down() {
			return 0
		}
		return 1
	}))
}

// Ledger reports the usage ledger's counters, read at scrape time.
func (m *Metrics) Ledger(stats func() usage.LedgerStats) {
	if m == nil {
		return
	}
	for result, get := range map[string]func(usage.LedgerStats) int64{
		"written": func(s usage.LedgerStats) int64 { return s.Written },
		"dropped": func(s usage.LedgerStats) int64 { return s.Dropped },
		"failed":  func(s usage.LedgerStats) int64 { return s.Failed },
	} {
		m.reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{Namespace: ns, Name: "ledger_records_total",
			Help:        "Usage ledger records by result: written to Postgres, dropped (buffer full) or failed (write error).",
			ConstLabels: prometheus.Labels{"result": result}}, func() float64 { return float64(get(stats())) }))
	}
}

// InFlight wraps a handler and counts the requests it is serving.
func (m *Metrics) InFlight(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.inFlight.Inc()
		defer m.inFlight.Dec()
		next.ServeHTTP(w, r)
	})
}
