package redisx

import (
	"context"
	"log/slog"
	"time"
)

// Coordination is the §8 seam consumed by the scheduler loop: locks
// guard the non-idempotent transitions (provisioning kickoff, teardown)
// and cooldowns prevent provision thrash per session and per VM size.
// A nil *Coordination (or disabled client) degrades to always-acquire /
// always-fresh so single-node deployments without Redis behave exactly
// as before. Redis errors fail open: the DB state machine (SKIP LOCKED
// claims + CAS transitions) remains the correctness authority; the
// coordination layer is a multi-replica efficiency/anti-thrash guard.
type Coordination struct {
	client *Client
	log    *slog.Logger
}

// Coordination wraps the client's lock/cooldown primitives.
func (c *Client) Coordination(log *slog.Logger) *Coordination {
	if c == nil || !c.Enabled() {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return &Coordination{client: c, log: log}
}

// Acquire takes the `lock:{scope}` lease (SET NX PX). ok=false means
// another replica holds it (caller skips this tick); Redis errors fail
// open (ok=true, no-op release) — the DB state machine remains the
// correctness authority. The release func is always non-nil when ok.
func (co *Coordination) Acquire(ctx context.Context, scope string, ttl time.Duration) (release func(), ok bool) {
	noop := func() {}
	if co == nil {
		return noop, true
	}
	// Fail open on Redis errors; skip only when another replica holds
	// the lease.
	token, held, err := co.client.Lock(ctx, scope, ttl)
	if err != nil {
		co.log.WarnContext(ctx, "redis lock unavailable; failing open", "scope", scope, "err", err)
		return noop, true
	}
	if !held {
		return nil, false
	}
	return func() {
		if err := co.client.Unlock(context.WithoutCancel(ctx), scope, token); err != nil && err != ErrDisabled {
			co.log.WarnContext(ctx, "redis unlock failed", "scope", scope, "err", err)
		}
	}, true
}

// Cooldown arms the `cooldown:{scope}` guard. true = fresh (proceed
// with the transition); false = already cooling down (skip). Errors
// fail open (true).
func (co *Coordination) Cooldown(ctx context.Context, scope string, ttl time.Duration) bool {
	if co == nil {
		return true
	}
	ok, err := co.client.Cooldown(ctx, scope, ttl)
	if err != nil {
		co.log.WarnContext(ctx, "redis cooldown unavailable; failing open", "scope", scope, "err", err)
		return true
	}
	return ok
}
