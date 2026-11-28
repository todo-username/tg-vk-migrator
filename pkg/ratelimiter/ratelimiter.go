package ratelimiter

import (
	"context"
	"sync"
	"time"
)

type RateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
	done     chan struct{}
	stop     sync.Once
}

func New(requestsPerSecond int) *RateLimiter {
	rate := time.Duration(max(1, requestsPerSecond))
	return &RateLimiter{
		interval: (time.Second-1)/rate + 1,
		done:     make(chan struct{}),
	}
}

// Pause delays requests from every worker sharing this limiter.
func (rl *RateLimiter) Pause(duration time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if until := time.Now().Add(duration); until.After(rl.next) {
		rl.next = until
	}
}

func (rl *RateLimiter) Wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-rl.done:
			return context.Canceled
		default:
		}

		rl.mu.Lock()
		now := time.Now()
		delay := rl.next.Sub(now)
		if delay <= 0 {
			rl.next = now.Add(rl.interval)
			rl.mu.Unlock()
			return nil
		}
		rl.mu.Unlock()

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-rl.done:
			timer.Stop()
			return context.Canceled
		}
	}
}

func (rl *RateLimiter) Stop() {
	rl.stop.Do(func() { close(rl.done) })
}
