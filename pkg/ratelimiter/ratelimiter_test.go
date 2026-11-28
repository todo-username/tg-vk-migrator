package ratelimiter

import (
	"context"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	rl := New(10)
	if rl == nil {
		t.Fatal("Expected non-nil RateLimiter")
	}
	defer rl.Stop()

	if rl.interval != 100*time.Millisecond || rl.done == nil {
		t.Error("Expected limiter interval and stop signal to be initialized")
	}
}

func TestWait(t *testing.T) {
	rl := New(10)
	defer rl.Stop()

	ctx := context.Background()

	start := time.Now()
	err := rl.Wait(ctx)
	duration := time.Since(start)

	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	// Первый вызов не ждёт.
	if duration > 100*time.Millisecond {
		t.Errorf("Expected fast wait, took %v", duration)
	}
}

func TestWaitWithCancelledContext(t *testing.T) {
	rl := New(10)
	defer rl.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Отменяем контекст сразу

	err := rl.Wait(ctx)
	if err == nil {
		t.Error("Expected error with cancelled context")
	}
	if err != context.Canceled {
		t.Errorf("Expected context.Canceled error, got %v", err)
	}
}

func TestStop(t *testing.T) {
	rl := New(10)
	rl.Stop()

	// Проверяем, что можем вызвать Stop несколько раз без паники
	rl.Stop()
}

func TestRateLimiting(t *testing.T) {
	requestsPerSecond := 5
	rl := New(requestsPerSecond)
	defer rl.Stop()

	ctx := context.Background()

	// Делаем больше запросов, чем лимит
	requests := requestsPerSecond + 3
	start := time.Now()

	for i := 0; i < requests; i++ {
		err := rl.Wait(ctx)
		if err != nil {
			t.Fatalf("Unexpected error on request %d: %v", i, err)
		}
	}

	duration := time.Since(start)

	// После первого запроса выдерживается интервал без стартового всплеска.
	extra := requests - 1
	expected := time.Duration(extra) * time.Second / time.Duration(requestsPerSecond)
	if duration < expected-50*time.Millisecond {
		t.Errorf("Expected at least %v for rate limiting, took %v", expected, duration)
	}
}

func TestPauseIsSharedAndCancelable(t *testing.T) {
	rl := New(100)
	defer rl.Stop()
	rl.Pause(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := rl.Wait(ctx); err != context.DeadlineExceeded {
		t.Fatalf("Wait = %v, expected the shared cooldown to outlast the context", err)
	}
}
