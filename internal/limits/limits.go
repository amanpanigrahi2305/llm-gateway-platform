// Package limits enforces per-key rate limits (requests and tokens per
// minute) and spend budgets (USD per day and per month). Counters live in a
// shared store (Redis), so every gateway replica sees the same numbers.
//
// Windows are fixed and in UTC: a minute, a calendar day, a calendar month.
// A fixed window is simple and cheap (one counter per window). Its weak
// point: a client can send a full minute's limit just before the minute ends
// and again just after, so a short burst can reach twice the limit.
package limits

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/amanpanigrahi2305/llm-gateway-platform/internal/config"
)

// Reasons a request is refused.
const (
	ReasonRequests  = "requests_per_minute"
	ReasonTokens    = "tokens_per_minute"
	ReasonDaily     = "daily_budget"
	ReasonMonthly   = "monthly_budget"
	ReasonStoreDown = "limit_store_down"
)

// Decision is the answer to "may this request go ahead?".
type Decision struct {
	Allowed    bool
	Reason     string        // which limit was hit, when not allowed
	Message    string        // a sentence for the client
	RetryAfter time.Duration // when the client may try again
	// Spend so far in this UTC day and month, when the key has a budget and
	// the store answered (for the budget metrics); nil otherwise.
	Spent *Spent
}

// Spent is a key's spend so far and its budgets, in USD (0 = no budget).
type Spent struct {
	Day, DayLimit     float64
	Month, MonthLimit float64
}

// StoreBackoff is how long Admit leaves the store alone after a store error:
// it applies the fail-open or fail-closed rule at once instead. A stuck store
// then costs one timeout per pod per StoreBackoff, not one per request.
// Found by chaos/03-redis-down.sh, where a hung Redis added up to 2.7 s to
// requests until the Redis client's own pool happened to start failing fast.
const StoreBackoff = time.Second

// SpendSource reports what each key has spent since a moment, in nano-USD
// (1e-9 USD). The usage ledger in Postgres is one: it is the record, while
// the store only holds counters.
type SpendSource interface {
	SpendSince(ctx context.Context, since time.Time) (map[string]int64, error)
}

// Limiter checks and counts usage per client key.
type Limiter struct {
	store     Store
	policies  map[string]config.Policy
	failOpen  bool // what to do when the store is down: allow (true) or refuse (false)
	log       *slog.Logger
	now       func() time.Time
	storeDown atomic.Bool
	retryAt   atomic.Int64 // Unix nanoseconds; before this, Admit does not call the store

	spend        SpendSource                     // nil: no rebuild of budget counters
	rebuildDelay time.Duration                   // wait after the store is back, so the ledger has flushed
	after        func(d time.Duration, f func()) // runs f after d; replaced in tests
	rebuilding   atomic.Bool                     // a rebuild is waiting or running
}

// New returns a Limiter. With failOpen, requests are allowed while the store
// is down; without it, they are refused with 503.
func New(store Store, policies map[string]config.Policy, failOpen bool, log *slog.Logger) *Limiter {
	return &Limiter{store: store, policies: policies, failOpen: failOpen, log: log, now: time.Now,
		after: func(d time.Duration, f func()) { time.AfterFunc(d, f) }}
}

// RebuildBudgetsFrom turns on the budget rebuild: each time the store comes
// back after an outage, the limiter waits delay (so usage records of the
// outage reach the ledger) and then raises today's and this month's spend
// counters to what src says each key spent. Found by chaos/03-redis-down.sh:
// with fail open, spend made while Redis is down was never counted, and a
// new, empty Redis restarted every budget from zero.
func (l *Limiter) RebuildBudgetsFrom(src SpendSource, delay time.Duration) {
	l.spend, l.rebuildDelay = src, delay
}

// RebuildBudgets raises each key's day and month spend counters to the spend
// in the SpendSource, never lowering one: a counter can be ahead of the
// ledger, which is written in the background. It needs a store that can
// raise counters (Redis and the memory store can).
func (l *Limiter) RebuildBudgets(ctx context.Context) error {
	raiser, ok := l.store.(CounterRaiser)
	if !ok || l.spend == nil {
		return nil
	}
	now := l.now().UTC()
	y, m, d := now.Date()
	month, err := l.spend.SpendSince(ctx, time.Date(y, m, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return fmt.Errorf("spend this month: %w", err)
	}
	day, err := l.spend.SpendSince(ctx, time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return fmt.Errorf("spend today: %w", err)
	}
	raised := 0
	raise := func(key string, n int64, ttl time.Duration) error {
		changed, err := raiser.RaiseTo(ctx, key, n, ttl)
		if changed {
			raised++
		}
		return err
	}
	for keyID, n := range day {
		w := l.window(keyID)
		if err := raise(w.day, n, w.untilDay+time.Hour); err != nil {
			return err
		}
	}
	for keyID, n := range month {
		w := l.window(keyID)
		if err := raise(w.month, n, w.untilMonth+time.Hour); err != nil {
			return err
		}
	}
	l.log.Info("budget counters rebuilt from the usage ledger", "keys", len(month), "raised", raised)
	return nil
}

// scheduleRebuild starts one rebuild after rebuildDelay, unless one is
// already waiting.
func (l *Limiter) scheduleRebuild() {
	if l.spend == nil || !l.rebuilding.CompareAndSwap(false, true) {
		return
	}
	l.after(l.rebuildDelay, func() {
		defer l.rebuilding.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := l.RebuildBudgets(ctx); err != nil {
			l.log.Warn("budget counters not rebuilt", "error", err.Error())
		}
	})
}

// window holds the counter keys for the current minute, day and month, and
// the time left until each one resets.
type window struct {
	requests, tokens, day, month      string
	untilMinute, untilDay, untilMonth time.Duration
}

func (l *Limiter) window(keyID string) window {
	now := l.now().UTC()
	minute := now.Truncate(time.Minute)
	y, m, d := now.Date()
	nextDay := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
	nextMonth := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
	return window{
		requests:    fmt.Sprintf("gw:rpm:%s:%d", keyID, minute.Unix()),
		tokens:      fmt.Sprintf("gw:tpm:%s:%d", keyID, minute.Unix()),
		day:         fmt.Sprintf("gw:usd:day:%s:%04d-%02d-%02d", keyID, y, m, d),
		month:       fmt.Sprintf("gw:usd:month:%s:%04d-%02d", keyID, y, m),
		untilMinute: minute.Add(time.Minute).Sub(now),
		untilDay:    nextDay.Sub(now),
		untilMonth:  nextMonth.Sub(now),
	}
}

// Admit checks a key's limits before a request, and counts the request.
//
// The request count is added first and then compared (one atomic INCR), so
// two replicas can never both let through the "last" request. Tokens and
// cost are only known after the answer, so Admit compares what was already
// used; Record adds the new usage. One request can therefore overshoot a
// token or USD limit, but the next one is refused.
func (l *Limiter) Admit(ctx context.Context, keyID, policy string) Decision {
	p := l.policies[policy]
	needsStore := p.RequestsPerMinute > 0 || p.TokensPerMinute > 0 || p.DailyUSD > 0 || p.MonthlyUSD > 0
	if needsStore && l.now().UnixNano() < l.retryAt.Load() {
		return l.storeDownDecision() // the store failed less than StoreBackoff ago
	}
	w := l.window(keyID)

	if p.RequestsPerMinute > 0 {
		n, err := l.store.IncrBy(ctx, w.requests, 1, 2*time.Minute)
		if err != nil {
			return l.storeFailed(err)
		}
		l.storeUp()
		if n > int64(p.RequestsPerMinute) {
			return refuse(ReasonRequests, w.untilMinute,
				"rate limit reached: %d requests per minute for this key", p.RequestsPerMinute)
		}
	}
	if p.TokensPerMinute > 0 || p.DailyUSD > 0 || p.MonthlyUSD > 0 {
		used, err := l.store.Get(ctx, w.tokens, w.day, w.month)
		if err != nil {
			return l.storeFailed(err)
		}
		l.storeUp()
		var spent *Spent
		if p.DailyUSD > 0 || p.MonthlyUSD > 0 {
			spent = &Spent{Day: float64(used[1]) / 1e9, DayLimit: p.DailyUSD, Month: float64(used[2]) / 1e9, MonthLimit: p.MonthlyUSD}
		}
		var d Decision
		switch {
		case p.TokensPerMinute > 0 && used[0] >= int64(p.TokensPerMinute):
			d = refuse(ReasonTokens, w.untilMinute,
				"rate limit reached: %d tokens per minute for this key", p.TokensPerMinute)
		case p.DailyUSD > 0 && used[1] >= nanoUSD(p.DailyUSD):
			d = refuse(ReasonDaily, w.untilDay,
				"daily budget of $%s for this key is used up; it resets at 00:00 UTC", usd(p.DailyUSD))
		case p.MonthlyUSD > 0 && used[2] >= nanoUSD(p.MonthlyUSD):
			d = refuse(ReasonMonthly, w.untilMonth,
				"monthly budget of $%s for this key is used up; it resets on the 1st (UTC)", usd(p.MonthlyUSD))
		default:
			d = Decision{Allowed: true}
		}
		d.Spent = spent
		return d
	}
	return Decision{Allowed: true}
}

// Record adds a finished request's tokens and cost to the key's counters.
// Errors are logged, never returned: the answer has already been sent.
func (l *Limiter) Record(ctx context.Context, keyID, policy string, tokens int, costUSD float64) {
	p := l.policies[policy]
	w := l.window(keyID)
	add := func(key string, n int64, ttl time.Duration) {
		if _, err := l.store.IncrBy(ctx, key, n, ttl); err != nil {
			l.storeFailed(err)
		}
	}
	if p.TokensPerMinute > 0 && tokens > 0 {
		add(w.tokens, int64(tokens), 2*time.Minute)
	}
	if cost := nanoUSD(costUSD); cost > 0 {
		if p.DailyUSD > 0 {
			add(w.day, cost, w.untilDay+time.Hour)
		}
		if p.MonthlyUSD > 0 {
			add(w.month, cost, w.untilMonth+time.Hour)
		}
	}
}

// storeFailed applies the fail-open or fail-closed rule, keeps Admit away
// from the store for StoreBackoff, and logs only when the store goes down,
// not once per request.
func (l *Limiter) storeFailed(err error) Decision {
	l.retryAt.Store(l.now().Add(StoreBackoff).UnixNano())
	if l.storeDown.CompareAndSwap(false, true) {
		l.log.Error("limit store is down", "fail_open", l.failOpen, "error", err.Error())
	}
	return l.storeDownDecision()
}

func (l *Limiter) storeDownDecision() Decision {
	if l.failOpen {
		return Decision{Allowed: true}
	}
	return Decision{Reason: ReasonStoreDown, RetryAfter: 5 * time.Second,
		Message: "the gateway cannot check rate limits right now; try again shortly"}
}

func (l *Limiter) storeUp() {
	if l.storeDown.CompareAndSwap(true, false) {
		l.log.Info("limit store is back")
		l.scheduleRebuild()
	}
}

// StoreDown reports whether the last store call failed.
func (l *Limiter) StoreDown() bool { return l.storeDown.Load() }

func refuse(reason string, retryAfter time.Duration, format string, args ...any) Decision {
	return Decision{Reason: reason, RetryAfter: retryAfter, Message: fmt.Sprintf(format, args...)}
}

// nanoUSD turns dollars into whole nano-dollars (1e-9 USD) for integer
// counters. Redis counts integers, and integers do not drift like floats.
func nanoUSD(dollars float64) int64 { return int64(math.Round(dollars * 1e9)) }

// usd prints dollars with as many digits as needed: 5, 0.25, 0.0001.
func usd(dollars float64) string { return strconv.FormatFloat(dollars, 'f', -1, 64) }
