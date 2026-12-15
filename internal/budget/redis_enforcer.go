// RedisEnforcer keeps each user's daily spend in one Redis key, so every
// FitGuard instance behind a load balancer shares the same ledger. Keys
// are fitguard:budget:<user>:<UTC date>. The check and the reservation
// happen in one Lua script, so parallel requests can't both pass.

package budget

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisEnforcer enforces per-user daily budgets with Redis as a shared
// ledger. Unlike MemoryEnforcer it never reads the request log: the Redis
// key is the only record of today's spend.
type RedisEnforcer struct {
	client     *redis.Client
	users      BudgetLookup
	prefix     string
	failClosed bool
}

// SetFailClosed makes Reserve refuse users with no configured budget
// instead of treating them as unlimited. See
// config.BudgetBackendConfig.FailClosed.
func (e *RedisEnforcer) SetFailClosed(failClosed bool) {
	e.failClosed = failClosed
}

// NewRedisEnforcer connects to Redis at url and returns an Enforcer backed by it.
func NewRedisEnforcer(url string, users BudgetLookup) (*RedisEnforcer, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parsing redis url: %w", err)
	}
	client := redis.NewClient(opts)
	if err := client.Ping(context.Background()).Err(); err != nil {
		return nil, err
	}
	return &RedisEnforcer{client: client, users: users, prefix: "fitguard:budget:"}, nil
}

// budgetKeyTTL lets a day's key outlive the day a little, so a request
// that settles just after midnight still finds its key.
const budgetKeyTTL = 26 * time.Hour

// reserveScript atomically checks and commits a reservation in one round trip.
var reserveScript = redis.NewScript(`
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
local estimate = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
if current + estimate > limit then
    return {0, tostring(current)}
end
redis.call('INCRBYFLOAT', KEYS[1], estimate)
redis.call('EXPIRE', KEYS[1], ttl)
return {1, tostring(current)}
`)

// reconcileScript adds actual minus estimate to the key. The delta is
// negative when the request cost less than reserved.
var reconcileScript = redis.NewScript(`
local delta = tonumber(ARGV[1])
if delta ~= 0 then
    redis.call('INCRBYFLOAT', KEYS[1], delta)
end
return 1
`)

// chargeScript adds unconditionally and keeps the key's expiry.
var chargeScript = redis.NewScript(`
redis.call('INCRBYFLOAT', KEYS[1], ARGV[1])
redis.call('EXPIRE', KEYS[1], ARGV[2])
return 1
`)

// Charge adds usd to today's counter for userID, even past the limit.
// Going through Reserve instead would drop the cost of exactly the users
// who most need charging: the ones it would push over.
func (e *RedisEnforcer) Charge(ctx context.Context, userID string, usd float64) error {
	if usd <= 0 {
		return nil
	}
	return chargeScript.Run(ctx, e.client, []string{e.key(userID)}, usd, budgetKeyTTL.Seconds()).Err()
}

func (e *RedisEnforcer) key(userID string) string {
	return e.prefix + userID + ":" + time.Now().UTC().Format("2006-01-02")
}

// reconcileTimeout bounds Release, which runs after the response and so
// can't use the request's context.
const reconcileTimeout = 5 * time.Second

// Reserve works like MemoryEnforcer.Reserve. A Redis error is returned as
// an error, not a denial.
func (e *RedisEnforcer) Reserve(ctx context.Context, userID string, estimatedCost float64) (Result, Release, error) {
	budget, skip, denied := checkConfigured(e.users, userID, e.failClosed)
	if denied != nil {
		return *denied, noopRelease, nil
	}
	if skip {
		return Result{Allowed: true}, noopRelease, nil
	}

	key := e.key(userID)

	// fail_closed means "can't check" is "refuse", as in MemoryEnforcer.
	// Every caller lets a request through on an error, so returning one
	// while Redis is down would make fail_closed do nothing.
	fail := func(err error) (Result, Release, error) {
		if e.failClosed {
			return Result{Allowed: false, Reason: "budget lookup failed and budget.fail_closed is enabled"}, noopRelease, nil
		}
		return Result{}, noopRelease, err
	}

	res, err := reserveScript.Run(ctx, e.client, []string{key},
		estimatedCost, budget.DailyLimitUSD, budgetKeyTTL.Seconds()).Result()
	if err != nil {
		return fail(fmt.Errorf("checking budget for %s via redis: %w", userID, err))
	}

	arr, ok := res.([]interface{})
	if !ok || len(arr) != 2 {
		return fail(fmt.Errorf("unexpected response shape from redis budget script: %#v", res))
	}
	allowed, ok := arr[0].(int64)
	if !ok {
		return fail(fmt.Errorf("unexpected \"allowed\" type from redis budget script: %#v (want int64)", arr[0]))
	}
	currentStr, ok := arr[1].(string)
	if !ok {
		return fail(fmt.Errorf("unexpected \"current\" type from redis budget script: %#v (want string)", arr[1]))
	}
	current, err := strconv.ParseFloat(currentStr, 64)
	if err != nil {
		return fail(fmt.Errorf("parsing redis budget script response %q: %w", currentStr, err))
	}

	if allowed == 0 {
		return Result{
			Allowed:   false,
			LimitUSD:  budget.DailyLimitUSD,
			SpentUSD:  current,
			Remaining: budget.DailyLimitUSD - current,
		}, noopRelease, nil
	}

	release := func(actualCost float64) {
		delta := actualCost - estimatedCost
		if delta == 0 {
			return
		}
		rctx, cancel := context.WithTimeout(context.Background(), reconcileTimeout)
		defer cancel()
		// Best effort: if this fails, the estimate stays counted, which
		// over-reports rather than hides spend.
		_ = reconcileScript.Run(rctx, e.client, []string{key}, delta).Err()
	}

	return Result{
		Allowed:   true,
		LimitUSD:  budget.DailyLimitUSD,
		SpentUSD:  current,
		Remaining: budget.DailyLimitUSD - current - estimatedCost,
	}, release, nil
}
