package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type localVKTransport struct {
	target      *url.URL
	transport   http.RoundTripper
	shouldStall func(string) bool
}

func (tr localVKTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Host {
	case "api.vk.com", tr.target.Host:
	default:
		return nil, errors.New("unexpected test request destination")
	}
	if tr.shouldStall(req.URL.Path) {
		// На этой ветке сервер не отправляет заголовки, поэтому тело ответа недоступно.
		ctx, cancel := context.WithTimeout(req.Context(), 250*time.Millisecond)
		defer cancel()
		req = req.Clone(ctx)
	} else {
		req = req.Clone(req.Context())
	}
	req.URL.Scheme, req.URL.Host = tr.target.Scheme, tr.target.Host
	req.Host = tr.target.Host
	return tr.transport.RoundTrip(req)
}

type audioUploadLog struct {
	nopLogger
	messages strings.Builder
}

func (l *audioUploadLog) Info(message string, fields ...any) {
	fmt.Fprintln(&l.messages, message, fields)
}
func (l *audioUploadLog) Warn(message string, fields ...any) {
	fmt.Fprintln(&l.messages, message, fields)
}
func (l *audioUploadLog) Error(message string, fields ...any) {
	fmt.Fprintln(&l.messages, message, fields)
}

type audioCommentDownload struct {
	TelegramDownloader
	file      []byte
	downloads int
}

func (d *audioCommentDownload) VisitCommentAttachments(_ context.Context, _ int64, _, _, _ int, _ int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		d.downloads++
		return &telegram.DownloadedFile{Type: domain.MediaTypeAudio, MimeType: "audio/ogg", Audio: telegram.AudioMetadata{Voice: true}, FileName: "audio_38.bin", Data: d.file}, nil
	})
}

func (s *commentMediaState) CancelCommentMediaUpload(_ context.Context, _ int64, slot string) error {
	delete(s.receipts, slot)
	return nil
}

func TestAudioCommentMP4UploadAndRecoveryOverHTTP(t *testing.T) {
	voice := audioFixture(t, "-c:a", "libopus", "-f", "ogg", "pipe:1")
	for _, stall := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_during_save=%t", stall), func(t *testing.T) {
			var saves, transfers atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/video.save":
					saves.Add(1)
					if r.FormValue("group_id") != "9" {
						t.Error("wrong video group")
					}
					if stall {
						cancel()
						<-r.Context().Done()
						return
					}
					publicationJSON(t, w, map[string]any{"response": map[string]any{
						"upload_url": "http://" + r.Host + "/video", "owner_id": -9, "video_id": 43, "access_key": "fixture_key",
					}})
				case "/video":
					transfers.Add(1)
					part, header, err := r.FormFile("video_file")
					if err != nil {
						t.Error(err)
						return
					}
					defer part.Close()
					mp4, err := io.ReadAll(part)
					if err != nil || header.Filename != "audio_38.mp4" || http.DetectContentType(mp4) != "video/mp4" {
						t.Errorf("invalid MP4 upload: filename=%q bytes=%d error=%v", header.Filename, len(mp4), err)
					}
					publicationJSON(t, w, map[string]int{"video_id": 43})
				default:
					t.Errorf("unexpected API method %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}, log)
			state := &commentMediaState{receipts: map[string]string{"37:0": "photo-9_11"}}
			var savedAttachment string
			state.SaveAttachmentFunc = func(_ context.Context, _ int64, attachment string) error {
				savedAttachment = attachment
				return nil
			}
			downloader := &audioCommentDownload{file: voice}
			post := &domain.Post{ID: 10, VKGroupID: 9}
			newService := func() *MigrationService {
				return &MigrationService{tgClient: downloader, vkClient: client, cfg: &config.Config{}, log: log}
			}
			newComment := func() *domain.Comment {
				return &domain.Comment{ID: 345, TelegramMessageID: 38, TelegramMediaThreadID: 40, VKAttachment: savedAttachment}
			}
			attachments, err := newService().commentAttachments(ctx, state, post, newComment())
			resumed, resumeErr := newService().commentAttachments(t.Context(), state, post, newComment())
			if stall {
				if !errors.Is(err, repository.ErrVKUploadPending) || !errors.Is(resumeErr, repository.ErrVKUploadPending) || transfers.Load() != 0 {
					t.Fatalf("ambiguous upload: error=%v resume=%v transfers=%d", err, resumeErr, transfers.Load())
				}
			} else {
				want := []string{"video-9_43_fixture_key"}
				if err != nil || resumeErr != nil || !slices.Equal(attachments, want) ||
					!slices.Equal(resumed, want) || state.receipts["38:0"] != want[0] || transfers.Load() != 1 {
					t.Fatalf("upload=%v %v resume=%v %v receipts=%v transfers=%d", attachments, err, resumed, resumeErr, state.receipts, transfers.Load())
				}
			}
			if saves.Load() != 1 || downloader.downloads != 1 || state.receipts["37:0"] != "photo-9_11" {
				t.Fatalf("saves=%d downloads=%d receipts=%v", saves.Load(), downloader.downloads, state.receipts)
			}
		})
	}
}
