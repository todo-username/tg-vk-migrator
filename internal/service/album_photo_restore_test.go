package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"slices"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type albumRestoreFixture struct {
	MockVKClient
	attachments []string
	edits       int
}

func (v *albumRestoreFixture) RestoreWallPhotoOrder(_ context.Context, groupID, postID int64, carousel bool, previous, desired []string) error {
	if groupID != 9 || postID != 99 || !carousel {
		return errors.New("unexpected wall target")
	}

	if slices.Equal(v.attachments, desired) {
		return nil
	}

	if !slices.Equal(v.attachments, previous) {
		return errors.New("unexpected wall attachment order")
	}

	if desired != nil {
		v.attachments = slices.Clone(desired)
		v.edits++

		return errors.New("response lost after editing")
	}

	return nil
}

func TestManualAlbumPhotoExclusionAndRestartRecovery(t *testing.T) {
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 9}
	posts := repository.NewPostRepository(db)
	mediaRepo := repository.NewMediaRepository(db)
	post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 21, MediaCount: 3,
		GroupedID: 42, Carousel: true, Text: "Исходная подпись", Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	var inputs []*domain.Media
	for _, id := range []int{21, 22, 23} {
		inputs = append(inputs, &domain.Media{TelegramFileID: fmt.Sprint(id), TelegramMessageID: id,
			TelegramFileType: domain.MediaTypePhoto, Status: domain.StatusPending})
	}
	if err := posts.CreateWithMedia(ctx, post, inputs); err != nil {
		t.Fatal(err)
	}
	rows, err := mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("seed album: %v, %v", rows, err)
	}
	if err := mediaRepo.MarkUploaded(ctx, rows[0].ID, "photo", "9_21"); err != nil {
		t.Fatal(err)
	}
	mediaID := rows[1].ID
	var jpegBytes bytes.Buffer
	if err := jpeg.Encode(&jpegBytes, image.NewGray(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	client := &albumRestoreFixture{}
	creates := 0
	var downloads []int
	var uploads []string
	available := false
	client.CreatePostFunc = func(_ context.Context, groupID int64, text string, attachments []string, _ string, carousel bool) (int64, error) {
		creates++
		if groupID != 9 || text != post.Text || !carousel || !slices.Equal(attachments, []string{"photo9_21", "photo9_23"}) {
			t.Fatalf("unexpected publication: %s %v", text, attachments)
		}
		client.attachments = slices.Clone(attachments)
		return 99, nil
	}
	client.UploadPhotoFunc = func(_ context.Context, _ int64, _ []byte, name string) (string, string, error) {
		uploads = append(uploads, name)
		return "photo", "9_" + name, nil
	}
	tg := &MockTGClient{PostMediaDownloaderFunc: func(_ int64, ids []int) func(context.Context, int, int, int64) (*telegram.DownloadedFile, error) {
		if slices.Contains(ids, 21) {
			t.Fatal("already saved photo entered a download batch")
		}
		return func(_ context.Context, id, _ int, _ int64) (*telegram.DownloadedFile, error) {
			downloads = append(downloads, id)
			if id == 22 && !available {
				return nil, context.DeadlineExceeded
			}
			return &telegram.DownloadedFile{Data: jpegBytes.Bytes(), FileName: fmt.Sprint(id), Type: "photo"}, nil
		}
	}}
	newService := func() *MigrationService {
		pool := open()
		return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: repository.NewMediaRepository(pool),
			postRepo: repository.NewPostRepository(pool), commentRepo: repository.NewCommentRepository(pool),
			cfg: &config.Config{RetryMaxAttempts: 1}, log: nopLogger{}}
	}
	svc := newService()
	if _, _, err := svc.publishPost(ctx, post); !errors.Is(err, context.DeadlineExceeded) || creates != 0 {
		t.Fatalf("publication without permission: creates=%d err=%v", creates, err)
	}
	if err := mediaRepo.ExcludeAlbumPhoto(ctx, post.ID, mediaID, 21, 23, "Telegram timeout"); err == nil {
		t.Fatal("mismatched message approved")
	}
	if err := mediaRepo.ExcludeAlbumPhoto(ctx, post.ID, mediaID, 21, 22, "Telegram timeout"); err != nil {
		t.Fatal(err)
	}

	if err := posts.MarkProcessing(ctx, post.ID); err != nil {
		t.Fatal(err)
	}

	vkID, edit, err := newService().publishPost(ctx, post)

	if err != nil || vkID != 99 || creates != 1 {
		t.Fatalf("publication after approval: id=%d creates=%d err=%v", vkID, creates, err)
	}
	if err := posts.MarkPublished(ctx, post.ID, vkID, edit); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, vkID); err != nil {
		t.Fatal(err)
	}
	if mapped, err := posts.FindPublishedVKPost(ctx, pair, 22); err != nil || mapped != vkID {
		t.Fatalf("excluded message lost its post mapping: %d %v", mapped, err)
	}
	if ids, err := svc.commentMessageIDs(ctx, post); err != nil || !slices.Equal(ids, []int{21, 22, 23}) {
		t.Fatalf("original reply positions changed: %v %v", ids, err)
	}
	if stats, err := posts.GetStats(ctx, 12, 9); err != nil || stats["excluded_media"] != 1 {
		t.Fatalf("exclusions not reported: %v %v", stats, err)
	}

	available = true
	if err := newService().RestoreAlbumPhoto(ctx, pair, 21, mediaID, 99); err == nil {
		t.Fatal("expected lost VK edit response")
	}
	for range 2 {
		if err := newService().RestoreAlbumPhoto(ctx, pair, 21, mediaID, 99); err != nil {
			t.Fatal(err)
		}
	}

	if creates != 1 || client.edits != 1 || !slices.Equal(uploads, []string{"23", "22"}) ||
		!slices.Equal(downloads, []int{22, 23, 22}) || !slices.Equal(client.attachments, []string{"photo9_21", "photo9_22", "photo9_23"}) {
		t.Fatalf("creates=%d edits=%d downloads=%v uploads=%v order=%v", creates, client.edits, downloads, uploads, client.attachments)
	}
	rows, err = mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil || rows[1].ID != mediaID || rows[1].Excluded || rows[1].ExclusionReason != "Telegram timeout" {
		t.Fatalf("exclusion history lost: rows=%v error=%v", rows, err)
	}
	if stats, err := posts.GetStats(ctx, 12, 9); err != nil || stats["excluded_media"] != 0 {
		t.Fatalf("restored photo still counted as excluded: %v %v", stats, err)
	}
}
