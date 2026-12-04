package service

import (
	"context"
	"errors"
	"os/exec"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type avatarRecoveryState struct{ pending bool }

func (*avatarRecoveryState) IsCurrent(context.Context, string, int64, int64, int64) (bool, error) {
	return false, nil
}
func (s *avatarRecoveryState) BeginAvatarUpload(context.Context, string, int64, int64, int64) error {
	if s.pending {
		return errUnresolvedAvatar
	}
	s.pending = true
	return nil
}
func (s *avatarRecoveryState) CancelAvatarUpload(context.Context, string, int64) error {
	s.pending = false
	return nil
}
func (*avatarRecoveryState) Save(context.Context, string, int64, int64, int64) error {
	return errSaveAvatar
}

var (
	errSaveAvatar       = errors.New("database unavailable after avatar update")
	errUnresolvedAvatar = errors.New("unresolved avatar update")
)

type avatarDownload struct{ TelegramDownloader }

func (avatarDownload) DownloadAvatar(ctx context.Context, _ *telegram.Avatar) ([]byte, error) {
	file, _, err := (storyPhotoDownload{}).DownloadStory(ctx, 1, 1, 0)
	return file.Data, err
}

func TestAvatarUpdateDoesNotRepeatAfterLocalSaveFailure(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	db := &avatarRecoveryState{}
	sets := 0
	get := func(context.Context, int64) (*telegram.Avatar, error) { return &telegram.Avatar{PhotoID: 54}, nil }
	set := func(context.Context, int64, []byte) error { sets++; return nil }
	for _, want := range []error{errSaveAvatar, errUnresolvedAvatar} {
		svc := &MigrationService{tgClient: avatarDownload{}, avatarRepo: db, cfg: &config.Config{}, log: nopLogger{}}

		err := svc.syncAvatar(t.Context(), "group", 12, 9, get, set)

		if !errors.Is(err, want) {
			t.Fatalf("avatar update=%v, want %v", err, want)
		}
	}
	if sets != 1 {
		t.Fatalf("set avatar called %d times", sets)
	}
}
