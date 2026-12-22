package redisx

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"sync"
	"time"
)

// Bus is the §10.2 cross-pod bridge transport: Publish delivers msg on
// channel; Subscribe returns a stream of messages for the channel until
// ctx is canceled. Implementations: the Redis Pub/Sub Bus (production)
// and the in-process LocalBus (single-pod deployments, tests).
type Bus interface {
	Publish(ctx context.Context, channel string, msg []byte) error
	Subscribe(ctx context.Context, channel string) (<-chan BusMessage, error)
}

// BusMessage is one bridged payload with its source channel.
type BusMessage struct {
	Channel string
	Payload []byte
}

// RedisBus adapts the Client to the Bus interface over Redis Pub/Sub.
func (c *Client) RedisBus() *RedisBus { return &RedisBus{client: c} }

// RedisBus is the production §10.2 bridge transport (channel
// `gw:tunnel:{sessionID}`, spec §7.3/§10.2).
type RedisBus struct {
	client *Client
}

// Publish implements Bus.
func (b *RedisBus) Publish(ctx context.Context, channel string, msg []byte) error {
	if !b.client.Enabled() {
		return ErrDisabled
	}
	return b.client.rdb.Publish(ctx, channel, msg).Err()
}

// Subscribe implements Bus. The returned channel is closed when ctx is
// canceled.
func (b *RedisBus) Subscribe(ctx context.Context, channel string) (<-chan BusMessage, error) {
	if !b.client.Enabled() {
		return nil, ErrDisabled
	}
	sub := b.client.rdb.Subscribe(ctx, channel)
	out := make(chan BusMessage, 64)
	go func() {
		defer close(out)
		defer func() { _ = sub.Close() }()
		for {
			select {
			case <-ctx.Done():
				return
			case m, ok := <-sub.Channel():
				if !ok {
					return
				}
				select {
				case out <- BusMessage{Channel: m.Channel, Payload: []byte(m.Payload)}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// LocalBus is an in-process fan-out Bus shared by Hubs inside one
// process (tests and the gateway's no-Redis fallback).
type LocalBus struct {
	mu   sync.Mutex
	subs map[string][]chan BusMessage
}

// NewLocalBus builds an empty LocalBus.
func NewLocalBus() *LocalBus { return &LocalBus{subs: map[string][]chan BusMessage{}} }

// Publish implements Bus (blocking fan-out to current subscribers).
func (b *LocalBus) Publish(_ context.Context, channel string, msg []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs == nil {
		b.subs = map[string][]chan BusMessage{}
	}
	for _, ch := range b.subs[channel] {
		select {
		case ch <- BusMessage{Channel: channel, Payload: append([]byte(nil), msg...)}:
		default:
			// Slow subscriber: drop rather than block the publisher
			// (tunnel frames are live-only; held frames are buffered
			// at the Hub layer).
		}
	}
	return nil
}

// Subscribe implements Bus.
func (b *LocalBus) Subscribe(ctx context.Context, channel string) (<-chan BusMessage, error) {
	if b.subs == nil {
		b.subs = map[string][]chan BusMessage{}
	}
	ch := make(chan BusMessage, 64)
	b.mu.Lock()
	b.subs[channel] = append(b.subs[channel], ch)
	b.mu.Unlock()
	go func() {
		<-ctx.Done()
		b.mu.Lock()
		defer b.mu.Unlock()
		remaining := b.subs[channel][:0]
		for _, c := range b.subs[channel] {
			if c != ch {
				remaining = append(remaining, c)
			}
		}
		b.subs[channel] = remaining
		close(ch)
	}()
	return ch, nil
}

func randomToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("lock-%d", time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}
