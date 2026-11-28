package vk

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestVKRateLimitWaitHonorsContext(t *testing.T) {
	for _, reply := range []string{"vk_code_6", "http_429"} {
		t.Run(reply, func(t *testing.T) {
			var calls atomic.Int32
			c := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if reply == "http_429" {
					w.Header().Set("Retry-After", "2")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				writeJSON(w, `{"error":{"error_code":6,"error_msg":"Too many requests per second"}}`)
			})
			ctx, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer stop()
			if err := c.CheckWallUpload(ctx, 10); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("request error = %v", err)
			}
			if count := calls.Load(); count != 1 {
				t.Fatalf("VK requests = %d, want 1 during cooldown", count)
			}
		})
	}
}
