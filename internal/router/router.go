// Package router maps a model alias (what the client asks for) to an ordered
// list of provider/model targets (what actually serves it). It also keeps a
// request alive through provider failures: it retries temporary errors with
// backoff, and it fails over to the next target in the list.
package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/config"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/providers"
	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/telemetry"
)

// tracer is the global OpenTelemetry tracer (a no-op until tracing is set up).
var tracer = otel.Tracer("github.com/amanpanigrahi2305/llm-gateway-platform/internal/router")

var (
	// ErrUnknownAlias means the client asked for a model alias that is not configured.
	ErrUnknownAlias = errors.New("unknown model alias")
	// ErrCircuitOpen means every target was skipped because its breaker is open.
	ErrCircuitOpen = errors.New("circuit breaker is open for every provider of this model")
	// ErrFirstTokenTimeout means a stream sent nothing within the provider's
	// first-token timeout. It wraps context.DeadlineExceeded, so clients get 504.
	ErrFirstTokenTimeout = fmt.Errorf("no first token in time: %w", context.DeadlineExceeded)
)

// Target is one provider/model pair behind an alias.
type Target struct {
	Provider providers.Provider
	Model    string
}

// String returns "provider/model", the key used in the price table.
func (t Target) String() string { return t.Provider.Name() + "/" + t.Model }

// Options control retries and circuit breakers.
type Options struct {
	MaxAttempts int           // tries per target, the first try included
	BackoffBase time.Duration // wait before the first retry; doubles on each retry
	BackoffMax  time.Duration // longest wait between two tries
	Breaker     BreakerConfig // one breaker per provider
	Log         *slog.Logger  // breaker state changes are logged here; nil means no logs
	// FirstTokenTimeout is, per provider name, the longest wait for the first
	// chunk of a stream. 0 or missing means no limit.
	FirstTokenTimeout map[string]time.Duration
	// OnBreakerChange, when set, is called on every breaker state change (for
	// metrics). It must not block.
	OnBreakerChange func(provider string, from, to State)
	// OnAttempt, when set, is called after every provider call with its
	// duration and result: "ok", or an error class (temporary, timeout,
	// target_unusable, request_rejected). It must not block.
	OnAttempt func(provider string, d time.Duration, result string)
}

// Outcome tells the caller what the router did, for the usage record.
type Outcome struct {
	Target    Target        // the target that answered, or the last one tried
	Attempts  int           // upstream calls made, retries included
	Failovers int           // targets passed over before the last one tried
	Upstream  time.Duration // time spent inside provider calls (the rest is gateway overhead)
}

// Router resolves aliases and sends requests to their targets.
type Router struct {
	aliases  map[string][]Target
	opts     Options
	breakers map[string]*Breaker                        // by provider name
	sleep    func(context.Context, time.Duration) error // replaced in tests
	randN    func(n int64) int64                        // random number in [0, n); replaced in tests
}

// New builds a Router from the config aliases and the built providers.
func New(aliases map[string][]string, provs map[string]providers.Provider, opts Options) (*Router, error) {
	opts.MaxAttempts = max(opts.MaxAttempts, 1)
	r := &Router{
		aliases:  make(map[string][]Target, len(aliases)),
		opts:     opts,
		breakers: make(map[string]*Breaker, len(provs)),
		sleep:    sleepContext,
		randN:    rand.Int64N,
	}
	for name := range provs {
		r.breakers[name] = NewBreaker(opts.Breaker, func(from, to State) {
			if opts.Log != nil {
				opts.Log.Warn("circuit breaker state changed", "provider", name, "from", from.String(), "to", to.String())
			}
			if opts.OnBreakerChange != nil {
				opts.OnBreakerChange(name, from, to)
			}
		})
	}
	for alias, targets := range aliases {
		for _, t := range targets {
			name, model, ok := config.SplitTarget(t)
			p, found := provs[name]
			if !ok || !found {
				return nil, fmt.Errorf("alias %s: unknown target %q", alias, t)
			}
			r.aliases[alias] = append(r.aliases[alias], Target{Provider: p, Model: model})
		}
	}
	return r, nil
}

// Aliases returns all alias names, sorted.
func (r *Router) Aliases() []string {
	names := make([]string, 0, len(r.aliases))
	for a := range r.aliases {
		names = append(names, a)
	}
	slices.Sort(names)
	return names
}

// Resolve returns the ordered targets for an alias.
func (r *Router) Resolve(alias string) ([]Target, error) {
	targets, ok := r.aliases[alias]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAlias, alias)
	}
	return targets, nil
}

// Chat sends a normal request, with retries and failover.
//
// The provider is called in streaming mode and the chunks are joined into one
// answer, so the first-token timeout protects normal requests too: a provider
// that sends nothing is given up on after ttft_timeout, not after the total
// timeout (5 minutes by default). Found by chaos/02-provider-slow.sh: with a
// non-streaming upstream call, every request waited for a slow provider and
// nothing failed over. The client gets nothing before the whole answer is in,
// so a failed try can always be retried or failed over, even after chunks
// arrived.
func (r *Router) Chat(ctx context.Context, alias string, req providers.ChatRequest) (*providers.ChatResponse, Outcome, error) {
	var resp *providers.ChatResponse
	out, err := r.run(ctx, alias, func(ctx context.Context, t Target) (bool, error) {
		req.Model = t.Model
		var text strings.Builder
		got := &providers.ChatResponse{}
		_, err := r.streamOnce(ctx, t, req, func(_ Target, c providers.Chunk) error {
			text.WriteString(c.Content)
			if c.FinishReason != "" {
				got.FinishReason = c.FinishReason
			}
			if c.Usage != nil {
				got.Usage = c.Usage // adapters report usage once, in the last chunk
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		got.Content = text.String()
		resp = got
		return false, nil
	})
	return resp, out, err
}

// ChatStream sends a streaming request. emit receives the serving target with
// each chunk, so the caller can set response headers before the first byte.
//
// Retries and failover happen only before the first chunk. After that, the
// client already has part of an answer, and a new answer from another try
// would not continue it: the client would get two answers glued together.
func (r *Router) ChatStream(ctx context.Context, alias string, req providers.ChatRequest,
	emit func(Target, providers.Chunk) error) (Outcome, error) {
	return r.run(ctx, alias, func(ctx context.Context, t Target) (bool, error) {
		req.Model = t.Model
		return r.streamOnce(ctx, t, req, emit)
	})
}

// streamOnce makes one streaming call. If no chunk arrives within the
// provider's first-token timeout, the call is cancelled. A stuck provider is
// then retried or failed over in seconds, not after the total timeout.
func (r *Router) streamOnce(ctx context.Context, t Target, req providers.ChatRequest,
	emit func(Target, providers.Chunk) error) (started bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := r.opts.FirstTokenTimeout[t.Provider.Name()]
	var timer *time.Timer
	if limit > 0 {
		timer = time.AfterFunc(limit, func() { cancel(ErrFirstTokenTimeout) })
		defer timer.Stop()
	}
	err = t.Provider.ChatStream(ctx, req, func(c providers.Chunk) error {
		if !started {
			started = true
			if timer != nil {
				timer.Stop()
			}
			trace.SpanFromContext(ctx).AddEvent("first chunk")
		}
		return emit(t, c)
	})
	if err != nil && !started && errors.Is(context.Cause(ctx), ErrFirstTokenTimeout) {
		err = &providers.Error{Provider: t.Provider.Name(),
			Message: fmt.Sprintf("no first token within %s", limit), Err: ErrFirstTokenTimeout}
	}
	return started, err
}

// tracedAttempt runs one provider call inside a client span named
// "chat {model}" with GenAI attributes. On failure the span gets the upstream
// HTTP status and an error class, never the error text (it can echo the prompt).
func (r *Router) tracedAttempt(ctx context.Context, attempt attemptFunc, t Target, try, index int) (bool, error) {
	ctx, span := tracer.Start(ctx, "chat "+t.Model, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String(telemetry.GenAIOperation, "chat"),
		attribute.String(telemetry.GenAIProvider, t.Provider.Name()),
		attribute.String(telemetry.GenAIRequestModel, t.Model),
		attribute.Int("llm_gateway.attempt", try),
		attribute.Int("llm_gateway.target_index", index),
	))
	defer span.End()
	callStart := time.Now()
	started, err := attempt(ctx, t)
	result := "ok"
	if err != nil {
		var pe *providers.Error
		if errors.As(err, &pe) && pe.Status != 0 {
			span.SetAttributes(attribute.Int(telemetry.HTTPStatus, pe.Status))
		}
		result = map[action]string{retry: "temporary", skip: "target_unusable", stop: "request_rejected"}[classify(err)]
		if errors.Is(err, context.DeadlineExceeded) {
			result = "timeout"
		}
		if ctx.Err() != nil {
			// The request's own context ended (client gone or shutdown); the
			// first-token timer cancels a child context, not this one.
			result = "client_gone"
		}
		span.SetAttributes(attribute.String(telemetry.ErrorType, result), attribute.Bool("llm_gateway.stream_started", started))
		span.SetStatus(codes.Error, result)
	}
	if r.opts.OnAttempt != nil {
		r.opts.OnAttempt(t.Provider.Name(), time.Since(callStart), result)
	}
	return started, err
}

// attemptFunc makes one upstream call to t. started is true when part of the
// answer already went to the client; such a call is never repeated.
type attemptFunc func(ctx context.Context, t Target) (started bool, err error)

// run tries the alias's targets in order. A target whose breaker is open is
// skipped. Each other target gets up to MaxAttempts tries for temporary
// errors, then the next target takes over.
func (r *Router) run(ctx context.Context, alias string, attempt attemptFunc) (Outcome, error) {
	targets, err := r.Resolve(alias)
	if err != nil {
		return Outcome{}, err
	}
	var out Outcome
	var lastErr error
	reqSpan := trace.SpanFromContext(ctx) // the request's span (events go here)
	for i, t := range targets {
		name := t.Provider.Name()
		b := r.breakers[name]
	tries:
		for try := 1; try <= r.opts.MaxAttempts; try++ {
			if try > 1 {
				wait := r.backoff(try - 1)
				reqSpan.AddEvent("retry backoff", trace.WithAttributes(
					attribute.String(telemetry.GenAIProvider, name), attribute.Int64("llm_gateway.backoff_ms", wait.Milliseconds())))
				if err := r.sleep(ctx, wait); err != nil {
					return out, err // the client left during the wait
				}
			}
			if !b.Allow() {
				reqSpan.AddEvent("target skipped: circuit breaker open", trace.WithAttributes(attribute.String(telemetry.GenAIProvider, name)))
				break // breaker open: go to the next target
			}
			out.Target, out.Failovers = t, i
			out.Attempts++
			callStart := time.Now()
			started, err := r.tracedAttempt(ctx, attempt, t, try, i)
			out.Upstream += time.Since(callStart)
			if err == nil {
				b.Success()
				return out, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				b.Abort() // the client left; this says nothing about the provider
				return out, err
			}
			act := classify(err)
			if act == retry {
				b.Failure()
			} else {
				b.Success() // the provider answered; the problem is the request or the config
			}
			if started {
				return out, err // part of the answer was sent: never try again
			}
			switch act {
			case stop:
				return out, err
			case skip:
				break tries // no retry: go to the next target
			}
			if errors.Is(err, ErrFirstTokenTimeout) {
				// A provider this slow is likely as slow on the next try: go
				// to the next target now (still counted against the breaker).
				break tries
			}
		}
	}
	if lastErr == nil {
		return out, ErrCircuitOpen
	}
	return out, lastErr
}

// BreakerStates returns the breaker state of each provider.
func (r *Router) BreakerStates() map[string]State {
	states := make(map[string]State, len(r.breakers))
	for name, b := range r.breakers {
		states[name] = b.State()
	}
	return states
}

// action is what the router does after a failed attempt.
type action int

const (
	retry action = iota // a temporary failure: try again, then fail over
	skip                // this target cannot serve the request: fail over at once
	stop                // the request itself is wrong: return the error to the client
)

// classify decides what to do after an error.
//   - 408, 429, 5xx, timeouts and connection errors are temporary: retry.
//   - 401, 403 and 404 mean the gateway's key or model name is wrong for this
//     provider. Another try will fail the same way, but another provider may work.
//   - Other 4xx (400, 413, 422, ...) mean the request is wrong. Every provider
//     would reject it, so the client gets the error at once.
func classify(err error) action {
	var pe *providers.Error
	if !errors.As(err, &pe) {
		return stop // not an upstream failure, for example a request that cannot be encoded
	}
	switch s := pe.Status; {
	case s == 0: // no HTTP response: connection refused, reset, timeout
		return retry
	case s == 408 || s == 429 || s >= 500:
		return retry
	case s == 401 || s == 403 || s == 404:
		return skip
	}
	return stop
}

// backoff returns the wait before retry n (1, 2, ...): a random time between 0
// and BackoffBase*2^(n-1), capped at BackoffMax ("full jitter"). The random
// part spreads out retries from many requests, so they do not all hit a
// recovering provider at the same moment.
func (r *Router) backoff(n int) time.Duration {
	ceiling := r.opts.BackoffMax
	if d := r.opts.BackoffBase << (n - 1); d > 0 && d < ceiling {
		ceiling = d
	}
	if ceiling <= 0 {
		return 0
	}
	return time.Duration(r.randN(int64(ceiling) + 1))
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
