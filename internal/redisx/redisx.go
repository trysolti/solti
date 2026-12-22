// Package redisx is the Redis coordination layer for the solti control
// plane (solti-oss spec §4, §8, §10.2): distributed locks (SET NX PX,
// key `lock:{scope}`), cooldowns (SET EX) that prevent provision/
// teardown thrash, the §4 login token bucket, and the Pub/Sub tunnel
// bridging transport (§10.2 channel `gw:tunnel:{sessionID}`).
//
// A nil/empty address disables the layer: callers fall back to the
// in-process defaults (single-node deployments without Redis keep
// working; compose/helm always ship Redis).
package redisx

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Client wraps the go-redis client. A nil Client (or !Enabled) means
// the coordination layer is disabled.
type Client struct {
	rdb redis.UniversalClient
}

// New builds a client for addr (host:port or redis:// URL). An empty
// addr returns a disabled client (nil, nil) — not an error: Redis is
// optional for single-node in-process deployments (§8).
func New(addr string) (*Client, error) {
	if addr == "" {
		return nil, nil
	}
	opt, err := redis.ParseURL(addr)
	if err != nil {
		// Fall back to bare host:port parsing.
		opt = &redis.Options{Addr: addr}
	}
	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redisx: connect %s: %w", addr, err)
	}
	return &Client{rdb: rdb}, nil
}

// Enabled reports whether a live Redis client is present.
func (c *Client) Enabled() bool { return c != nil && c.rdb != nil }

// Close releases the underlying connections.
func (c *Client) Close() error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Close()
}

// ErrDisabled marks coordination calls on a disabled client. Callers
// treat the layer as absent (single-node in-process semantics).
var ErrDisabled = errors.New("redisx: redis coordination layer disabled")

// --- §8 distributed locks ---

// Lock implements the §8 lock: `SET lock:{scope} <token> NX PX <ttl>`.
// ok=false means another holder owns the lock (or the layer is
// disabled-skip; see Coordination wrapper semantics at call sites).
func (c *Client) Lock(ctx context.Context, scope string, ttl time.Duration) (token string, ok bool, err error) {
	if !c.Enabled() {
		return "", false, ErrDisabled
	}
	token = randomToken()
	res, err := c.rdb.SetNX(ctx, lockKey(scope), token, ttl).Result()
	if err != nil {
		return "", false, fmt.Errorf("redisx: lock %s: %w", scope, err)
	}
	return token, res, nil
}

// Unlock releases a lock held with token (compare-and-delete; a stale
// holder never releases a newer lock).
func (c *Client) Unlock(ctx context.Context, scope, token string) error {
	if !c.Enabled() {
		return ErrDisabled
	}
	if token == "" {
		return nil
	}
	return c.rdb.Eval(ctx, unlockScript, []string{lockKey(scope)}, token).Err()
}

const unlockScript = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0`

func lockKey(scope string) string { return "lock:" + scope }

// --- §8 cooldowns ---

// Cooldown arms the §8 cooldown for scope (SET NX EX). acquired=true on
// a fresh cooldown; false means scope is already cooling down (callers
// skip the guarded transition this tick).
func (c *Client) Cooldown(ctx context.Context, scope string, ttl time.Duration) (acquired bool, err error) {
	if !c.Enabled() {
		return false, ErrDisabled
	}
	res, err := c.rdb.SetNX(ctx, "cooldown:"+scope, "1", ttl).Result()
	if err != nil {
		return false, fmt.Errorf("redisx: cooldown %s: %w", scope, err)
	}
	return res, nil
}

// --- §4 login token bucket ---

// ThrottleAllow peeks the §4 token bucket for key without consuming.
// Buckets hold the FAILURE budget: capacity tokens, refilled
// continuously at capacity/window; Fail consumes. A bucket starts full,
// so first-time emails are always allowed.
func (c *Client) ThrottleAllow(ctx context.Context, key string, max int, window time.Duration) bool {
	if !c.Enabled() {
		return true // disabled layer never blocks
	}
	allowed, err := throttle(ctx, c.rdb, key, max, window, false)
	if err != nil {
		return true // fail-open: Redis outage must not lock users out
	}
	return allowed
}

// ThrottleFail records a failed attempt by consuming one bucket token.
func (c *Client) ThrottleFail(ctx context.Context, key string, max int, window time.Duration) {
	if !c.Enabled() {
		return
	}
	_, _ = throttle(ctx, c.rdb, key, max, window, true)
}

// throttle runs the atomic token-bucket Lua script. Tokens refill
// continuously at max/window; consume=true pops one token.
func throttle(ctx context.Context, rdb redis.UniversalClient, key string, max int, window time.Duration, consume bool) (bool, error) {
	capacity := float64(max)
	if capacity <= 0 || window <= 0 {
		return true, nil
	}
	rate := capacity / window.Seconds() // tokens per second
	res, err := rdb.Eval(ctx, throttleScript, []string{"ratelimit:" + key},
		capacity, rate, time.Now().UnixMilli(), consume).Result()
	if err != nil {
		return false, err
	}
	vals, ok := res.([]any)
	if !ok || len(vals) < 2 {
		return false, fmt.Errorf("redisx: unexpected throttle script result %v", res)
	}
	if consumed, ok := vals[0].(int64); ok && consumed == 1 {
		return true, nil
	}
	return vals[1].(int64) == 1, nil
}

const throttleScript = `
local capacity = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local now_ms = tonumber(ARGV[3])
local consume = tonumber(ARGV[4])
local state = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(state[1])
local ts = tonumber(state[2])
if tokens == nil or ts == nil then
	tokens = capacity
	ts = now_ms
end
local elapsed_ms = now_ms - ts
if elapsed_ms > 0 then
	tokens = math.min(capacity, tokens + elapsed_ms / 1000.0 * rate)
end
local consumed = 0
if consume == 1 and tokens >= 1 then
	tokens = tokens - 1
	consumed = 1
end
local ttl = math.ceil(capacity / rate) * 2 + 60
redis.call('HMSET', KEYS[1], 'tokens', tokens, 'ts', now_ms)
redis.call('EXPIRE', KEYS[1], ttl)
return {consumed, tokens >= 1 and 1 or 0}`
