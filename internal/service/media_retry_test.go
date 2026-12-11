package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type retryPostMedia struct{ postMediaState }

func (s *retryPostMedia) CancelMediaUpload(context.Context, int64) error {
	s.pending = false
	return nil
}

type retryCommentMedia struct{ commentMediaState }

func (s *retryCommentMedia) CancelCommentMediaUpload(_ context.Context, _ int64, slot string) error {
	delete(s.receipts, slot)
	return nil
}

func TestPublicationMediaRetryReusesTelegramDownload(t *testing.T) {
	for _, path := range []string{"post", "comment"} {
		t.Run(path, func(t *testing.T) {
			for _, scenario := range []struct {
				name          string
				failure       error
				wantUploads   int
				downloadFails bool
				cancel        bool
			}{
				{name: "temporary", failure: vk.ErrUploadBeforeSave, wantUploads: 3},
				{name: "shared budget after Telegram failure", failure: vk.ErrUploadBeforeSave, wantUploads: 2, downloadFails: true},
				{name: "invalid VK parameters", failure: api.ErrParam, wantUploads: 1},
				{name: "canceled", failure: vk.ErrUploadBeforeSave, wantUploads: 1, cancel: true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					downloads, uploads := 0, 0
					source := testPhotoJPEG(t, 12, 12)
					tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
						downloads++
						if scenario.downloadFails && downloads == 1 {
							return nil, errors.New("temporary Telegram failure")
						}
						return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, FileName: "source.jpg", Data: source}, nil
					}}
					photo := func(_ context.Context, groupID int64, data []byte, name string) (string, string, error) {
						uploads++
						if groupID != 9 || name != "source.jpg" || !bytes.Equal(data, source) {
							t.Fatalf("unexpected upload: group=%d name=%q data=%x", groupID, name, data)
						}
						if scenario.cancel {
							cancel()
						}
						return "", "", scenario.failure
					}
					post := &domain.Post{ID: 1, VKGroupID: 9, MediaCount: 1}
					postState := &retryPostMedia{postMediaState{media: domain.Media{ID: 2, TelegramMessageID: 145, TelegramFileType: domain.MediaTypeDocument}}}
					comment := &domain.Comment{ID: 3, TelegramMediaThreadID: 10, TelegramMessageID: 145}
					commentState := &retryCommentMedia{commentMediaState{receipts: make(map[string]string)}}
					if path == "comment" {
						commentState.GetPendingByPostIDFunc = func(context.Context, int64) ([]*domain.Comment, error) {
							return []*domain.Comment{comment}, nil
						}
						commentState.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
							return commentState, func() {}, nil
						}
					}
					svc := &MigrationService{tgClient: tg, vkClient: &MockVKClient{UploadPhotoFunc: photo},
						mediaRepo: postState, commentRepo: commentState, cfg: &config.Config{RetryMaxAttempts: 3}, log: nopLogger{}}

					var err error
					if path == "post" {
						_, _, err = svc.publishPost(ctx, post)
					} else {
						svc.tgClient = retryCommentDownloader{MockTGClient: tg}
						err = svc.migrateComments(ctx, post, 4, true, false)
					}

					wantErr := scenario.failure
					if scenario.cancel {
						wantErr = context.Canceled
					}
					wantDownloads := 1
					if scenario.downloadFails {
						wantDownloads++
					}
					if !errors.Is(err, wantErr) || uploads != scenario.wantUploads || downloads != wantDownloads || postState.pending || len(commentState.receipts) != 0 {
						t.Fatalf("error=%v, uploads=%d, downloads=%d, post pending=%t, comment receipts=%v", err, uploads, downloads, postState.pending, commentState.receipts)
					}
				})
			}
		})
	}
}

type retryCommentDownloader struct{ *MockTGClient }

func (d retryCommentDownloader) VisitCommentAttachments(ctx context.Context, channelID int64, _, id, _ int, size int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		return d.DownloadMedia(ctx, channelID, id, 0, size)
	})
}

type retryFailureLog struct {
	nopLogger
	fields map[string]any
}

func (l *retryFailureLog) Error(message string, fields ...any) {
	if message != "Failed to migrate post" {
		return
	}
	l.fields = make(map[string]any)
	for i := 0; i < len(fields); i += 2 {
		l.fields[fields[i].(string)] = fields[i+1]
	}
}

func TestMigratePostLogsFailureCountAndCooldownThreshold(t *testing.T) {
	db := sql.OpenDB(roundPostConnector{conn: &roundPostSQL{t: t}})
	t.Cleanup(func() { _ = db.Close() })
	log := &retryFailureLog{}
	svc := &MigrationService{postRepo: repository.NewPostRepository(db), log: log, cfg: &config.Config{RetryMaxAttempts: 5}}
	post := &domain.Post{ID: 1, RetryCount: 6}

	err := svc.migratePost(t.Context(), post)

	if err == nil || log.fields["post_failure_count"] != 7 || log.fields["cooldown_threshold"] != 5 || log.fields["max_attempts"] != nil {
		t.Fatalf("error=%v, log fields=%v", err, log.fields)
	}
}

func (*retryPostMedia) UpdateStatus(context.Context, int64, string, string) error {
	return nil
}

type albumMediaState struct {
	mediaRepository
	slots []postMediaState
}

func (s *albumMediaState) GetByPostID(context.Context, int64) ([]*domain.Media, error) {
	var media []*domain.Media
	for _, slot := range s.slots {
		item := slot.media
		item.VKUploadPending = slot.pending
		media = append(media, &item)
	}
	return media, nil
}

func (s *albumMediaState) UpdateStatus(_ context.Context, id int64, status, _ string) error {
	s.slots[id-1].media.Status = status
	return nil
}

func (s *albumMediaState) BeginMediaUpload(ctx context.Context, id int64, kind, value string) error {
	return s.slots[id-1].BeginMediaUpload(ctx, id, kind, value)
}

func (s *albumMediaState) MarkUploaded(ctx context.Context, id int64, kind, value string) error {
	return s.slots[id-1].MarkUploaded(ctx, id, kind, value)
}

func TestProcessMediaBatchesOnlyUnsavedAlbumMembersOnRestart(t *testing.T) {
	interrupted := errors.New("interrupted Telegram download")
	var batches [][]int
	var downloads []int
	newService := func(state *albumMediaState, stopAt int) *MigrationService {
		client := &MockTGClient{PostMediaDownloaderFunc: func(channel int64, ids []int) func(context.Context, int, int, int64) (*telegram.DownloadedFile, error) {
			if channel != -1000000000012 {
				t.Fatalf("unexpected channel %d", channel)
			}
			batches = append(batches, slices.Clone(ids))
			return func(_ context.Context, id, index int, _ int64) (*telegram.DownloadedFile, error) {
				if !slices.Contains(ids, id) || index != id-10 {
					t.Fatalf("download out of scope: id=%d index=%d batch=%v", id, index, ids)
				}
				downloads = append(downloads, id)
				if id == stopAt {
					return nil, interrupted
				}
				return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, FileName: fmt.Sprint(id), Data: []byte("fixture")}, nil
			}
		}}
		vkClient := &MockVKClient{UploadDocumentFunc: func(_ context.Context, _ int64, _ []byte, name string) (string, string, error) {
			return "doc", "-9_" + name, nil
		}}
		return &MigrationService{tgClient: client, vkClient: vkClient, mediaRepo: state, cfg: &config.Config{}, log: nopLogger{}}
	}
	ctx := t.Context()
	channel := int64(-1000000000012)
	if result, _, err := newService(&albumMediaState{}, 0).processMedia(ctx, &domain.Post{TelegramChannelID: channel}); err != nil || len(result) != 0 || len(batches) != 0 {
		t.Fatalf("empty post: result=%v, error=%v, batches=%v", result, err, batches)
	}

	state := &albumMediaState{}
	for i := range 3 {
		state.slots = append(state.slots, postMediaState{media: domain.Media{ID: int64(i + 1),
			TelegramMessageID: i + 10, TelegramMediaIndex: i, TelegramFileType: domain.MediaTypeDocument}})
	}
	post := &domain.Post{TelegramChannelID: channel, MediaCount: 3}
	if _, _, err := newService(state, 11).processMedia(ctx, post); !errors.Is(err, interrupted) {
		t.Fatalf("interrupted attempt: %v", err)
	}

	restarted := &albumMediaState{slots: slices.Clone(state.slots)}
	want := []string{"doc-9_10", "doc-9_11", "doc-9_12"}
	for range 2 {
		resumed, _, err := newService(restarted, 0).processMedia(ctx, post)
		if err != nil || !slices.Equal(resumed, want) {
			t.Fatalf("resumed album: %v, %v", resumed, err)
		}
	}
	if !slices.EqualFunc(batches, [][]int{{10, 11, 12}, {11, 12}}, slices.Equal[[]int]) || !slices.Equal(downloads, []int{10, 11, 11, 12}) {
		t.Fatalf("batches=%v, downloads=%v", batches, downloads)
	}
}
