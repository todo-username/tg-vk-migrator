package service

import (
	"context"
	"errors"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
)

type pollState struct {
	pending      bool
	attachment   string
	saveFailures int
	onBegin      func()
}

func (p *pollState) BeginPoll(context.Context, int64) (string, error) {
	if p.pending {
		return "", errors.New("unresolved VK poll")
	}
	if p.attachment != "" {
		return p.attachment, nil
	}
	p.pending = true
	if p.onBegin != nil {
		p.onBegin()
	}
	return "", nil
}
func (p *pollState) SavePoll(_ context.Context, _ int64, attachment string) error {
	if p.saveFailures > 0 {
		p.saveFailures--
		return errors.New("write failed")
	}
	p.attachment = attachment
	p.pending = false
	return nil
}
func (p *pollState) CancelPoll(context.Context, int64) error { p.pending = false; return nil }

func TestPreparePollReusesResultOrStopsOnRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		want     string
	}{{"retry local save", 1, "poll-9_42"}, {"lost local ID", 2, ""}} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &pollState{saveFailures: tc.failures}
			calls := 0
			client := &MockVKClient{CreatePollFunc: func(context.Context, int64, string, []string, bool, bool, bool, int64) (string, error) {
				calls++
				return "poll-9_42", nil
			}}
			post := &domain.Post{ID: 1, VKGroupID: 9, Poll: &domain.Poll{}}
			for i := 0; i < 2; i++ {
				svc := &MigrationService{vkClient: client, cfg: &config.Config{RetryMaxAttempts: 2}, log: nopLogger{}}

				got, err := svc.preparePoll(t.Context(), repo, post)

				if got != tc.want || (err != nil) != (tc.want == "") {
					t.Fatalf("run %d: poll=%q, err=%v", i, got, err)
				}
			}
			if calls != 1 {
				t.Fatalf("created %d polls", calls)
			}
		})
	}
}

func TestPreparePollReleasesReservationOnCancellationBeforeSend(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	repo := &pollState{onBegin: cancel}
	svc := &MigrationService{vkClient: &MockVKClient{CreatePollFunc: func(context.Context, int64, string, []string, bool, bool, bool, int64) (string, error) {
		t.Fatal("called VK after cancellation")
		return "", nil
	}}}

	_, err := svc.preparePoll(ctx, repo, &domain.Post{ID: 1, Poll: &domain.Poll{}})

	if !errors.Is(err, context.Canceled) || repo.pending {
		t.Fatalf("pending=%t err=%v", repo.pending, err)
	}
}
