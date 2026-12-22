package server

import (
	"context"
	"time"

	"github.com/solti-oss/solti/internal/redisx"
)

// redisThrottle is the §4 production LoginThrottle: the Redis token
// bucket (internal/redisx) shared across API replicas. Buckets hold the
// failure budget per email; Allow peeks, Fail consumes (see redisx for
// the exact contract). Redis outages fail open so an infra blip never
// locks users out of their own deployment.
type redisThrottle struct {
	client *redisx.Client
	max    int
	window time.Duration
}

// NewRedisThrottle builds the distributed login limiter over client.
func NewRedisThrottle(client *redisx.Client, maxFailures int, window time.Duration) LoginThrottle {
	return &redisThrottle{client: client, max: maxFailures, window: window}
}

func (t *redisThrottle) Allow(email string) bool {
	return t.client.ThrottleAllow(context.Background(), "login:"+email, t.max, t.window)
}

func (t *redisThrottle) Fail(email string) {
	t.client.ThrottleFail(context.Background(), "login:"+email, t.max, t.window)
}
