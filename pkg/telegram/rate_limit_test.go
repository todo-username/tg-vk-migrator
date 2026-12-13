package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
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

type floodTestLogger struct {
	logger.Logger
	fields []any
}

func (l *floodTestLogger) Warn(msg string, fields ...any) { l.fields = fields }

func TestTelegramFloodWaitReportsRPCAndTotals(t *testing.T) {
	limiter := ratelimiter.New(100)
	defer limiter.Stop()
	log := &floodTestLogger{Logger: logger.NewLogger()}
	next := telegramclient.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return tgerr.New(420, "FLOOD_WAIT_2")
	})
	rpc := telegramRateLimit(limiter, log).Handle(next)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	err := rpc(ctx, &tg.UploadGetFileRequest{}, &tg.UploadFileBox{})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RPC error = %v", err)
	}
	got := fmt.Sprint(log.fields)
	for _, want := range []string{"method upload.getFile", "requests 1", "flood_waits 1", "wait_total 2s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestTelegramFloodWaitAcrossConcurrentWorkersAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := ratelimiter.New(100)
		defer limiter.Stop()
		calls := 0
		log := &floodTestLogger{Logger: logger.NewLogger()}
		rpc := telegramRateLimit(limiter, log).Handle(telegramclient.InvokeFunc(func(_ context.Context, input bin.Encoder, _ bin.Decoder) error {
			calls++
			if _, file := input.(*tg.UploadGetFileRequest); file && calls <= 2 {
				return tgerr.New(420, "FLOOD_WAIT_2")
			}
			return nil
		}))
		download := make(chan error, 1)
		otherCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		go func() { download <- rpc(t.Context(), &tg.UploadGetFileRequest{}, &tg.UploadFileBox{}) }()
		synctest.Wait()
		otherErr := rpc(otherCtx, &tg.HelpGetConfigRequest{}, &tg.Config{})
		err := <-download
		slowStart := time.Now()
		for range 31 {
			if err := rpc(t.Context(), &tg.HelpGetConfigRequest{}, &tg.Config{}); err != nil {
				t.Fatal(err)
			}
		}
		slowElapsed := time.Since(slowStart)
		// Один уже выданный интервал ещё использует пониженную частоту.
		_ = rpc(t.Context(), &tg.HelpGetConfigRequest{}, &tg.Config{})
		recoveredStart := time.Now()
		_ = rpc(t.Context(), &tg.HelpGetConfigRequest{}, &tg.Config{})

		if !errors.Is(otherErr, context.DeadlineExceeded) || err != nil || calls != 36 {
			t.Fatalf("other worker=%v, download=%v, requests=%d", otherErr, err, calls)
		}
		if slowElapsed != 620*time.Millisecond || time.Since(recoveredStart) != 10*time.Millisecond {
			t.Fatalf("reduced intervals = %v, recovered interval = %v", slowElapsed, time.Since(recoveredStart))
		}
		if !strings.Contains(fmt.Sprint(log.fields), "interval_multiplier 2") ||
			!strings.Contains(fmt.Sprint(log.fields), "wait_total 4s") {
			t.Fatalf("second wait diagnostics = %v", log.fields)
		}
	})
}

func TestTelegramFloodWaitRecoversOneStepAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := ratelimiter.New(5)
		defer limiter.Stop()
		calls := 0
		var timestamps []time.Time
		rpc := telegramRateLimit(limiter, &floodTestLogger{}).Handle(telegramclient.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			calls++
			if calls <= 3 {
				return tgerr.New(420, "FLOOD_WAIT_2")
			}
			timestamps = append(timestamps, time.Now())
			return nil
		}))

		for range 130 {
			if err := rpc(t.Context(), &tg.MessagesGetRepliesRequest{}, &tg.MessagesMessagesBox{}); err != nil {
				t.Fatal(err)
			}
		}

		if slow, intermediate, recovered := timestamps[63].Sub(timestamps[62]), timestamps[65].Sub(timestamps[64]), timestamps[129].Sub(timestamps[128]); slow != 800*time.Millisecond || intermediate != 400*time.Millisecond || recovered != 200*time.Millisecond {
			t.Fatalf("unexpected recovery intervals: %v, %v, %v", slow, intermediate, recovered)
		}
	})
}

func TestTelegramRepliesFloodWaitSurvivesOtherRPCSuccesses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := ratelimiter.New(5)
		defer limiter.Stop()
		log := &floodTestLogger{}
		replies := 0
		rpc := telegramRateLimit(limiter, log).Handle(telegramclient.InvokeFunc(func(_ context.Context, input bin.Encoder, _ bin.Decoder) error {
			if _, ok := input.(*tg.MessagesGetRepliesRequest); ok {
				replies++
				if replies == 1 || replies == 32 {
					return tgerr.New(420, "FLOOD_WAIT_2")
				}
			}
			return nil
		}))

		for range 31 {
			if err := rpc(t.Context(), &tg.MessagesGetRepliesRequest{}, &tg.MessagesMessagesBox{}); err != nil {
				t.Fatal(err)
			}
			if err := rpc(t.Context(), &tg.HelpGetConfigRequest{}, &tg.Config{}); err != nil {
				t.Fatal(err)
			}
		}

		if replies != 33 || !strings.Contains(fmt.Sprint(log.fields), "interval_multiplier 4") {
			t.Fatalf("repeated flood wait did not retain reduced rate: replies=%d fields=%v", replies, log.fields)
		}
	})
}

func TestBackgroundGetMessagesKeepsFloodIntervalBetweenBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := ratelimiter.New(5)
		defer limiter.Stop()
		var calls []time.Time
		rpc := telegramRateLimit(limiter, &floodTestLogger{}).Handle(telegramclient.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			calls = append(calls, time.Now())
			if len(calls) == 1 {
				return tgerr.New(420, "FLOOD_WAIT_25")
			}
			return nil
		}))

		for range 2 {
			ctx := WithCommentThreadSource(t.Context(), true)
			if err := rpc(ctx, &tg.ChannelsGetMessagesRequest{}, &tg.MessagesMessagesBox{}); err != nil {
				t.Fatal(err)
			}
		}

		if len(calls) != 3 || calls[1].Sub(calls[0]) < 25*time.Second || calls[2].Sub(calls[1]) < 25*time.Second {
			t.Fatalf("unexpected background request times: %v", calls)
		}
	})
}
