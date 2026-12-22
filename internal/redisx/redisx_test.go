package redisx

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func newTestClient(t *testing.T) (*Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := New("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("connect miniredis: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, mr
}

func TestNewDisabledOnEmptyAddr(t *testing.T) {
	c, err := New("")
	if err != nil || c != nil {
		t.Fatalf("empty addr must build a disabled client, got (%v, %v)", c, err)
	}
	if c.Enabled() {
		t.Fatal("nil client must report disabled")
	}
	if _, _, err := c.Lock(context.Background(), "x", time.Second); err != ErrDisabled {
		t.Fatalf("Lock on disabled client: got %v, want ErrDisabled", err)
	}
	if ok, err := c.Cooldown(context.Background(), "x", time.Second); ok || err != ErrDisabled {
		t.Fatalf("Cooldown on disabled client: got (%v, %v)", ok, err)
	}
}

func TestLockExclusiveAndUnlock(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()

	tok1, ok1, err := c.Lock(ctx, "provision/s1", 5*time.Second)
	if err != nil || !ok1 {
		t.Fatalf("first lock: ok=%v err=%v", ok1, err)
	}
	_, ok2, _ := c.Lock(ctx, "provision/s1", 5*time.Second)
	if ok2 {
		t.Fatal("second lock must fail while held")
	}
	if err := c.Unlock(ctx, "provision/s1", tok1); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	_, ok3, _ := c.Lock(ctx, "provision/s1", 5*time.Second)
	if !ok3 {
		t.Fatal("lock must be re-acquirable after unlock")
	}
}

func TestUnlockStaleTokenNoop(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	if _, ok, _ := c.Lock(ctx, "teardown/s1", 5*time.Second); !ok {
		t.Fatal("lock failed")
	}
	if err := c.Unlock(ctx, "teardown/s1", "stale-token"); err != nil {
		t.Fatalf("stale unlock must not error: %v", err)
	}
	_, ok, _ := c.Lock(ctx, "teardown/s1", 5*time.Second)
	if ok {
		t.Fatal("stale token must not have released the lock")
	}
}

func TestCooldownOnce(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	ok, err := c.Cooldown(ctx, "provision/s1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("fresh cooldown: ok=%v err=%v", ok, err)
	}
	ok, _ = c.Cooldown(ctx, "provision/s1", time.Minute)
	if ok {
		t.Fatal("second cooldown within ttl must report already-cooling")
	}
}

func TestLockTTLExpiry(t *testing.T) {
	c, mr := newTestClient(t)
	ctx := context.Background()
	if _, ok, _ := c.Lock(ctx, "x", 100*time.Millisecond); !ok {
		t.Fatal("lock failed")
	}
	mr.FastForward(200 * time.Millisecond)
	if _, ok, _ := c.Lock(ctx, "x", 100*time.Millisecond); !ok {
		t.Fatal("expired lock must be re-acquirable")
	}
}

func TestThrottleTokenBucket(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	const max = 3
	window := time.Minute

	// Allow never consumes: fresh bucket is always allowed.
	for i := 0; i < 10; i++ {
		if !c.ThrottleAllow(ctx, "a@x", max, window) {
			t.Fatalf("Allow #%d on fresh bucket must not block", i)
		}
	}
	// max-1 failures keep the bucket positive; the max'th failure empties it.
	for i := 0; i < max-1; i++ {
		c.ThrottleFail(ctx, "a@x", max, window)
		if !c.ThrottleAllow(ctx, "a@x", max, window) {
			t.Fatalf("Allow within %d failures must pass (failed %d)", max, i+1)
		}
	}
	c.ThrottleFail(ctx, "a@x", max, window)
	if c.ThrottleAllow(ctx, "a@x", max, window) {
		t.Fatal("Allow after the max'th failure must block")
	}

	// Continuous refill at max/window tokens per second (client clock
	// drives the bucket): max=2 @ 1s window → 1.2 tokens after 600ms.
	time.Sleep(600 * time.Millisecond)
	if !c.ThrottleAllow(ctx, "a@x", max, time.Second) {
		t.Fatal("bucket must refill continuously")
	}

	// Buckets are per-email.
	if !c.ThrottleAllow(ctx, "b@x", max, window) {
		t.Fatal("other email bucket must be independent")
	}
}

func TestThrottleDisabledFailOpen(t *testing.T) {
	var c *Client
	if !c.ThrottleAllow(context.Background(), "a@x", 1, time.Minute) {
		t.Fatal("disabled layer must fail open")
	}
	c.ThrottleFail(context.Background(), "a@x", 1, time.Minute) // must not panic
}

func TestLocalBusFanOut(t *testing.T) {
	bus := NewLocalBus()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub1, err := bus.Subscribe(ctx, "gw:tunnel:s1")
	if err != nil {
		t.Fatal(err)
	}
	sub2, err := bus.Subscribe(ctx, "gw:tunnel:s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Publish(ctx, "gw:tunnel:s1", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	for name, sub := range map[string]<-chan BusMessage{"sub1": sub1, "sub2": sub2} {
		select {
		case m := <-sub:
			if string(m.Payload) != "hello" {
				t.Fatalf("%s payload %q", name, m.Payload)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s did not receive publish", name)
		}
	}
}

func TestLocalBusUnsubscribeOnCtxCancel(t *testing.T) {
	bus := NewLocalBus()
	ctx, cancel := context.WithCancel(context.Background())
	sub, err := bus.Subscribe(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-sub // closed by unsubscribe
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = bus.Publish(context.Background(), "ch", []byte("after"))
	}()
	wg.Wait()
}

func TestRedisBusPubSub(t *testing.T) {
	c, _ := newTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := c.RedisBus()
	sub, err := bus.Subscribe(ctx, "gw:tunnel:s1")
	if err != nil {
		t.Fatal(err)
	}
	// Pub/Sub delivery is asynchronous; let the RedisBus subscriber settle.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := bus.Publish(ctx, "gw:tunnel:s1", []byte("bridge")); err != nil {
			t.Fatal(err)
		}
		select {
		case m := <-sub:
			if string(m.Payload) != "bridge" || m.Channel != "gw:tunnel:s1" {
				t.Fatalf("got %q on %q", m.Payload, m.Channel)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no pubsub delivery in time")
		}
	}
}
