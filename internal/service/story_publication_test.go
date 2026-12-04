package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type storyDownload struct {
	TelegramDownloader
}

func (storyDownload) DownloadStory(context.Context, int64, int, int64) (*telegram.DownloadedFile, time.Time, error) {
	return &telegram.DownloadedFile{}, time.Now().Add(time.Hour), nil
}

type storyPublicationState struct {
	storyRepository
	pending bool
}

func (s *storyPublicationState) Claim(context.Context, int64, int64, int) (string, bool, error) {
	// Model an expired claim and a previous upload that has already been saved.
	return "existing receipt", true, nil
}

func (s *storyPublicationState) BeginStoryPublication(context.Context, int64, int64, int) error {
	if s.pending {
		return errors.New("unresolved VK publication")
	}
	s.pending = true
	return nil
}

func (s *storyPublicationState) MarkPublished(context.Context, int64, int64, int, int64) error {
	return errors.New("database unavailable after VK success")
}

func (s *storyPublicationState) ScheduleRetry(context.Context, int64, int64, int) error {
	return nil
}

func TestMigrateStoryDoesNotRepublishAfterLosingVKID(t *testing.T) {
	state := &storyPublicationState{}
	publishes := 0
	client := &MockVKClient{
		PublishStoryFunc: func(_ context.Context, groupID int64, receipt string) (int64, error) {
			publishes++
			if groupID != 9 || receipt != "existing receipt" {
				t.Fatalf("publish target=%d, receipt=%q", groupID, receipt)
			}
			return 42, nil
		},
		UploadStoryMediaFunc: func(context.Context, int64, []byte, bool) (string, error) {
			t.Fatal("re-uploaded story media")
			return "", nil
		},
	}
	mapping := domain.ChannelMapping{TelegramChannelID: 2, VKGroupID: 9}
	for _, want := range []string{"VK story 42 was published but could not be saved", "unresolved VK publication"} {
		svc := &MigrationService{tgClient: storyDownload{}, vkClient: client, storyRepo: state, cfg: &config.Config{}, log: nopLogger{}}

		id, err := svc.MigrateStory(t.Context(), mapping, 3)

		if id != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("migration = %d, %v, want %q", id, err, want)
		}
	}
	if publishes != 1 {
		t.Fatalf("published %d times", publishes)
	}
}
