package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	telegramclient "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func TestFloodWaitStopsOtherTelegramRequests(t *testing.T) {
	limiter := ratelimiter.New(100)
	defer limiter.Stop()
	calls := 0
	next := telegramclient.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		calls++
		return tgerr.New(420, "FLOOD_WAIT_2")
	})
	client := telegramRateLimit(limiter, logger.NewLogger()).Handle(next)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if err := client(ctx, &tg.HelpGetConfigRequest{}, &tg.Config{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first request = %v", err)
	}
	otherCtx, stopOther := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stopOther()
	if err := client(otherCtx, &tg.HelpGetConfigRequest{}, &tg.Config{}); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("second worker: error=%v, total requests=%d", err, calls)
	}
}
