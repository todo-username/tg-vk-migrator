package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type postMediaState struct {
	mediaRepository
	media   domain.Media
	pending bool
	save    func(string, string) error
}

func (s *postMediaState) GetByPostID(context.Context, int64) ([]*domain.Media, error) {
	current := s.media
	current.VKUploadPending = s.pending
	return []*domain.Media{&current}, nil
}

func (s *postMediaState) BeginMediaUpload(context.Context, int64, string, string) error {
	if s.pending {
		return errors.New("unresolved VK upload")
	}
	s.pending = true
	return nil
}

func (s *postMediaState) SaveMediaVideoReservation(context.Context, int64, string) error {
	return nil
}

func (s *postMediaState) MarkUploaded(_ context.Context, _ int64, kind, id string) error {
	if s.save != nil {
		if err := s.save(kind, id); err != nil {
			return err
		}
	}
	s.pending = false
	s.media.Status = domain.StatusCompleted
	s.media.VKAttachmentType, s.media.VKAttachmentID = kind, id
	return nil
}

func postMediaService(file *telegram.DownloadedFile, client VKClient) *MigrationService {
	return &MigrationService{
		tgClient: &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
			return file, nil
		}},
		mediaRepo: &postMediaState{media: domain.Media{ID: 1, TelegramMessageID: 10, TelegramFileType: file.Type}},
		vkClient:  client,
		cfg:       &config.Config{},
		log:       nopLogger{},
	}
}

func TestProcessMediaStopsAfterLostUploadIDAndRestart(t *testing.T) {
	state := &postMediaState{
		media: domain.Media{ID: 1, TelegramMessageID: 10, TelegramFileType: domain.MediaTypePhoto},
		save:  func(string, string) error { return errors.New("database unavailable after VK upload") },
	}
	downloads, uploads := 0, 0
	data := testPhotoJPEG(t, 12, 12)
	tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		downloads++
		return &telegram.DownloadedFile{Type: domain.MediaTypePhoto, Data: data}, nil
	}}
	vk := &MockVKClient{UploadPhotoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		uploads++
		return "photo", "-9_42", nil
	}}
	post := &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1}

	first := &MigrationService{mediaRepo: state, tgClient: tg, vkClient: vk, cfg: &config.Config{}, log: nopLogger{}}
	attachments, _, firstErr := first.processMedia(t.Context(), post)
	restarted := &MigrationService{mediaRepo: state, tgClient: tg, vkClient: vk, cfg: &config.Config{}, log: nopLogger{}}
	resumed, _, resumedErr := restarted.processMedia(t.Context(), post)

	if firstErr == nil || !strings.Contains(firstErr.Error(), "database unavailable") || len(attachments) != 0 ||
		resumedErr == nil || !strings.Contains(resumedErr.Error(), "unresolved VK upload") || len(resumed) != 0 ||
		uploads != 1 || downloads != 1 {
		t.Fatalf("first=%v/%v, resumed=%v/%v, uploads=%d, downloads=%d", attachments, firstErr, resumed, resumedErr, uploads, downloads)
	}
}

func TestProcessMediaRetriesSavingIDWithoutRepeatingUpload(t *testing.T) {
	saves, uploads := 0, 0
	data := testPhotoJPEG(t, 12, 12)
	state := &postMediaState{
		media: domain.Media{ID: 1, TelegramMessageID: 10, TelegramFileType: domain.MediaTypePhoto},
		save: func(kind, id string) error {
			saves++
			if kind != "photo" || id != "-9_42" {
				t.Fatalf("saved unexpected attachment: %s%s", kind, id)
			}
			if saves == 1 {
				return errors.New("temporary database failure")
			}
			return nil
		},
	}
	tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		return &telegram.DownloadedFile{Type: domain.MediaTypePhoto, Data: data}, nil
	}}
	client := &MockVKClient{UploadPhotoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		uploads++
		return "photo", "-9_42", nil
	}}
	for i := 0; i < 2; i++ {
		svc := &MigrationService{mediaRepo: state, tgClient: tg, vkClient: client,
			cfg: &config.Config{RetryMaxAttempts: 2}, log: nopLogger{}}

		attachments, _, err := svc.processMedia(t.Context(), &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1})

		if err != nil || !slices.Equal(attachments, []string{"photo-9_42"}) {
			t.Fatalf("run %d: attachments=%v, error=%v", i+1, attachments, err)
		}
	}
	if saves != 2 || uploads != 1 || state.pending {
		t.Fatalf("saves=%d, uploads=%d, pending=%t", saves, uploads, state.pending)
	}
}

type commentMediaState struct {
	MockCommentRepository
	receipts map[string]string
}

func (s *commentMediaState) CheckCommentMediaUploads(context.Context, int64) error {
	for _, receipt := range s.receipts {
		if receipt == "" {
			return repository.ErrVKUploadPending
		}
	}
	return nil
}

func (s *commentMediaState) CommentMediaUpload(_ context.Context, _ int64, slot string) (string, error) {
	if value, ok := s.receipts[slot]; ok && value == "" {
		return "", errors.New("unresolved VK upload")
	}
	return s.receipts[slot], nil
}

func (s *commentMediaState) BeginCommentMediaUpload(_ context.Context, _ int64, slot string) error {
	s.receipts[slot] = ""
	return nil
}

func (s *commentMediaState) SaveCommentMediaUpload(_ context.Context, _ int64, slot, receipt string) error {
	if receipt == "photo-9_2" {
		return errors.New("database unavailable after second VK upload")
	}
	s.receipts[slot] = receipt
	return nil
}

func (s *commentMediaState) SaveCommentPhotoUpload(ctx context.Context, commentID int64, slot, attachment string, _ domain.CommentPhotoReceipt) error {
	return s.SaveCommentMediaUpload(ctx, commentID, slot, attachment)
}

type albumDownload struct {
	TelegramDownloader
	downloads *int
	data      []byte
}

func (d albumDownload) VisitCommentAttachments(_ context.Context, _ int64, _, member, _ int, _ int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		*d.downloads++
		return &telegram.DownloadedFile{Type: domain.MediaTypePhoto, FileName: strconv.Itoa(member), Data: d.data}, nil
	})
}

func TestCommentMediaStopsAfterLostSecondUploadIDAndRestart(t *testing.T) {
	state := &commentMediaState{receipts: make(map[string]string)}
	state.SaveAttachmentFunc = func(context.Context, int64, string) error {
		t.Error("stored a complete album after losing an attachment ID")
		return nil
	}
	var uploads []string
	downloads := 0
	vk := &MockVKClient{UploadPhotoFunc: func(_ context.Context, _ int64, _ []byte, name string) (string, string, error) {
		uploads = append(uploads, name)
		return "photo", fmt.Sprintf("-9_%s", name), nil
	}}
	post := &domain.Post{ID: 2, VKGroupID: 9}
	for _, want := range []string{"database unavailable", "unresolved VK upload"} {
		svc := &MigrationService{tgClient: albumDownload{downloads: &downloads, data: testPhotoJPEG(t, 12, 12)}, vkClient: vk, cfg: &config.Config{}, log: nopLogger{}}
		comment := &domain.Comment{ID: 3, TelegramMediaThreadID: 10, TelegramAlbumIDs: []int{1, 2, 3}}

		attachments, err := svc.commentAttachments(t.Context(), state, post, comment)

		if err == nil || !strings.Contains(err.Error(), want) || len(attachments) != 0 {
			t.Errorf("attachment result=%v, error=%v, want %q", attachments, err, want)
		}
	}
	if !slices.Equal(uploads, []string{"1", "2"}) || downloads != 2 || state.receipts["1:0"] != "photo-9_1" {
		t.Fatalf("VK uploads = %v, Telegram downloads=%d, first receipt=%q", uploads, downloads, state.receipts["1:0"])
	}
}

type storyMediaState struct {
	storyPublicationState
	uploadPending bool
}

func (*storyMediaState) Claim(context.Context, int64, int64, int) (string, bool, error) {
	return "", true, nil
}

func (s *storyMediaState) BeginStoryUpload(context.Context, int64, int64, int) error {
	if s.uploadPending {
		return errors.New("unresolved VK upload")
	}
	s.uploadPending = true
	return nil
}

func (*storyMediaState) SaveUpload(context.Context, int64, int64, int, string) error {
	return errors.New("database unavailable after story upload")
}

type storyPhotoDownload struct{ TelegramDownloader }

func (storyPhotoDownload) DownloadStory(context.Context, int64, int, int64) (*telegram.DownloadedFile, time.Time, error) {
	var data bytes.Buffer
	err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return &telegram.DownloadedFile{Type: domain.MediaTypePhoto, Data: data.Bytes()}, time.Now().Add(time.Hour), err
}

func TestMigrateStoryStopsAfterLostUploadReceiptAndRestart(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	state := &storyMediaState{}
	uploads := 0
	vk := &MockVKClient{
		UploadStoryMediaFunc: func(context.Context, int64, []byte, bool) (string, error) {
			uploads++
			return "test receipt", nil
		},
		PublishStoryFunc: func(context.Context, int64, string) (int64, error) {
			t.Fatal("attempted to publish story without saved upload receipt")
			return 0, nil
		},
	}
	mapping := domain.ChannelMapping{TelegramChannelID: 2, VKGroupID: 9}
	for _, want := range []string{"database unavailable", "unresolved VK upload"} {
		svc := &MigrationService{tgClient: storyPhotoDownload{}, vkClient: vk, storyRepo: state, cfg: &config.Config{}, log: nopLogger{}}

		id, err := svc.MigrateStory(t.Context(), mapping, 3)

		if id != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("story result=%d, error=%v, want %q", id, err, want)
		}
	}
	if uploads != 1 {
		t.Fatalf("VK uploads = %d", uploads)
	}
}

func TestCommentResumeReusesSavedVideoWithoutDownloading(t *testing.T) {
	state := &commentMediaState{receipts: map[string]string{"1:0": "video-9_41_key"}}
	var stored string
	state.SaveAttachmentFunc = func(_ context.Context, _ int64, value string) error {
		stored = value
		return nil
	}
	downloads, uploads := 0, 0
	client := &MockVKClient{UploadPhotoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		uploads++
		return "photo", "-9_42", nil
	}}
	post := &domain.Post{ID: 2, VKGroupID: 9}
	svc := &MigrationService{tgClient: albumDownload{downloads: &downloads, data: testPhotoJPEG(t, 12, 12)},
		vkClient: client, cfg: &config.Config{}, log: nopLogger{}}
	comment := &domain.Comment{ID: 3, TelegramMediaThreadID: 10, TelegramAlbumIDs: []int{1, 2}}

	got, err := svc.commentAttachments(t.Context(), state, post, comment)

	if err != nil || !slices.Equal(got, []string{"video-9_41_key", "photo-9_42"}) ||
		stored != "video-9_41_key,photo-9_42" || downloads != 1 || uploads != 1 {
		t.Fatalf("attachments=%v saved=%q downloads=%d uploads=%d error=%v", got, stored, downloads, uploads, err)
	}
}
