// Package budget enforces per-user daily spending limits. A request
// reserves its estimated cost before the upstream call and settles to the
// real cost afterwards. MemoryEnforcer (this file) works inside one
// process; RedisEnforcer shares the ledger between instances. Days are UTC.
package budget

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// SpendLookup returns a user's logged spend since a given time.
// Satisfied by *logging.Store.
type SpendLookup interface {
	SpendSince(ctx context.Context, userID string, since time.Time) (float64, error)
}

// BudgetLookup returns a user's daily limit and whether one is configured.
// It is an interface, not a map, because limits change while FitGuard
// runs. Satisfied by *config.Settings.
type BudgetLookup interface {
	Budget(userID string) (config.Budget, bool)
}

// Result describes the outcome of a budget check.
type Result struct {
	Allowed   bool
	LimitUSD  float64
	SpentUSD  float64
	Remaining float64
	// Reason explains a denial that is not a plain over-the-limit case.
	Reason string
}

// Release swaps a reservation's estimate for the real cost (0 if the
// request failed). Call it exactly once per successful Reserve.
type Release func(actualCost float64)

var noopRelease Release = func(float64) {}

// Enforcer enforces budget limits on incoming requests.
type Enforcer interface {
	Reserve(ctx context.Context, userID string, estimatedCost float64) (Result, Release, error)
}

// Charger is an Enforcer that keeps its own spend counter (Redis) and so
// must be told about cost that arrives later, such as a settled batch.
// Unlike Reserve it always adds: a cost already spent can't be refused.
// MemoryEnforcer doesn't need it, because it reads spend from the log.
type Charger interface {
	Charge(ctx context.Context, userID string, usd float64) error
}

// MemoryEnforcer enforces budgets within one process: logged spend comes
// from the database, in-flight reservations from memory. Use
// RedisEnforcer when several instances share the same users.
type MemoryEnforcer struct {
	store      SpendLookup
	users      BudgetLookup
	failClosed bool

	mu       sync.Mutex
	inFlight map[string]float64 // userID -> sum of reserved, not-yet-released cost
}

// New creates a MemoryEnforcer that reads spend from store and limits
// from users.
func New(store SpendLookup, users BudgetLookup) *MemoryEnforcer {
	return &MemoryEnforcer{store: store, users: users, inFlight: make(map[string]float64)}
}

// NewFailClosed is New, but with failClosed set it refuses users with no
// configured budget, and refuses when spend can't be read. See
// config.BudgetBackendConfig.FailClosed.
func NewFailClosed(store SpendLookup, users BudgetLookup, failClosed bool) *MemoryEnforcer {
	e := New(store, users)
	e.failClosed = failClosed
	return e
}

// NoBudgetReason is the denial message used when fail-closed enforcement
// is on and a key's user has no configured budget.
const NoBudgetReason = "no daily budget is configured for this key's user, and budget.fail_closed is enabled"

// checkConfigured decides whether userID is metered, unmetered or refused.
// A refusal is a *Result, not an error, because callers treat a Reserve
// error as "the check broke" and let the request through. A limit of 0
// is an explicit "unmetered"; fail_closed only catches a missing entry.
func checkConfigured(users BudgetLookup, userID string, failClosed bool) (b config.Budget, skip bool, denied *Result) {
	budget, hasLimit := users.Budget(userID)
	if !hasLimit {
		if failClosed {
			return config.Budget{}, false, &Result{Allowed: false, Reason: NoBudgetReason}
		}
		return config.Budget{}, true, nil
	}
	if budget.DailyLimitUSD <= 0 {
		return budget, true, nil
	}
	return budget, false, nil
}

// Reserve admits the request if today's logged spend, plus what is
// already reserved, plus estimatedCost stays within the limit, and holds
// the estimate until Release. The lock covers the spend lookup too, so
// two parallel requests can't both see the same room.
func (e *MemoryEnforcer) Reserve(ctx context.Context, userID string, estimatedCost float64) (Result, Release, error) {
	budget, skip, denied := checkConfigured(e.users, userID, e.failClosed)
	if denied != nil {
		return *denied, noopRelease, nil
	}
	if skip {
		return Result{Allowed: true}, noopRelease, nil
	}

	since := startOfDayUTC(time.Now())

	e.mu.Lock()
	defer e.mu.Unlock()

	spent, err := e.store.SpendSince(ctx, userID, since)
	if err != nil {
		// fail_closed means "can't check" is "refuse", not "allow".
		if e.failClosed {
			return Result{
				Allowed: false,
				Reason:  "budget lookup failed and budget.fail_closed is enabled",
			}, noopRelease, nil
		}
		return Result{}, noopRelease, fmt.Errorf("checking budget for %s: %w", userID, err)
	}

	reserved := e.inFlight[userID]
	projected := spent + reserved + estimatedCost

	if projected > budget.DailyLimitUSD {
		return Result{
			Allowed:   false,
			LimitUSD:  budget.DailyLimitUSD,
			SpentUSD:  spent,
			Remaining: budget.DailyLimitUSD - spent - reserved,
		}, noopRelease, nil
	}

	e.inFlight[userID] = reserved + estimatedCost
	release := func(float64) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.inFlight[userID] -= estimatedCost
		if e.inFlight[userID] < 0 {
			e.inFlight[userID] = 0
		}
	}

	return Result{
		Allowed:   true,
		LimitUSD:  budget.DailyLimitUSD,
		SpentUSD:  spent,
		Remaining: budget.DailyLimitUSD - projected,
	}, release, nil
}

func startOfDayUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
