package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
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
		// The server sends no headers on this branch, so there is no body to read.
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

func (d *audioCommentDownload) DownloadCommentAttachments(_ context.Context, _ int64, _, _, _ int, _ int64, upload func(*telegram.DownloadedFile) error) error {
	d.downloads++
	return upload(&telegram.DownloadedFile{Type: domain.MediaTypeAudio, MimeType: "audio/ogg", FileName: "audio_38.bin", Data: d.file})
}

func (s *commentMediaState) CancelCommentMediaUpload(_ context.Context, _ int64, slot string) error {
	delete(s.receipts, slot)
	return nil
}

func TestAudioDocumentStagesOverHTTP(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	voice, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=d=0.25",
		"-c:a", "libopus", "-f", "ogg", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		timeouts  int32
		saveStall bool
		cancel    bool
		want      string
		transfers int32
		saves     int32
		videos    int32
	}{
		{name: "one preliminary timeout then document success", timeouts: 1, want: "doc-9_42", transfers: 2, saves: 1},
		{name: "bounded retries then MP4 fallback", timeouts: 2, want: "video-9_43", transfers: 2, videos: 1},
		{name: "ambiguous docs.save blocks restart", saveStall: true, transfers: 1, saves: 1},
		{name: "parent cancellation during preliminary transfer", cancel: true, transfers: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var transfers, servers, saves, videos, videoTransfers atomic.Int32
			const secret = "signed-secret-should-not-leak"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reply := func(payload any) {
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(payload); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
				uploadURL := func(path string) string { return "http://" + r.Host + path + "?signature=" + secret }
				switch r.URL.Path {
				case "/method/docs.getWallUploadServer":
					servers.Add(1)
					if r.FormValue("group_id") != "9" {
						t.Error("wrong document group")
					}
					reply(map[string]any{"response": map[string]any{"upload_url": uploadURL("/file")}})
				case "/file":
					attempt := transfers.Add(1)
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Errorf("parse multipart: %v", err)
						return
					}
					part, header, err := r.FormFile("file")
					if err != nil {
						t.Errorf("missing file: %v", err)
						return
					}
					data, readErr := io.ReadAll(part)
					part.Close()
					if readErr != nil || header.Filename != "audio_38.mp3" || header.Header.Get("Content-Type") != "audio/mpeg" || http.DetectContentType(data) != "audio/mpeg" {
						t.Errorf("unexpected document payload: filename=%q MIME=%q bytes=%d error=%v", header.Filename, header.Header.Get("Content-Type"), len(data), readErr)
					}
					if tc.cancel {
						cancel()
					}
					if tc.cancel || attempt <= tc.timeouts {
						<-r.Context().Done()
						return
					}
					reply(map[string]string{"file": "fixture-receipt"})
				case "/method/docs.save":
					saves.Add(1)
					if r.FormValue("file") != "fixture-receipt" {
						t.Error("docs.save did not receive the preliminary receipt")
					}
					if tc.saveStall {
						<-r.Context().Done()
						return
					}
					reply(map[string]any{"response": map[string]any{"type": "doc", "doc": map[string]int{"owner_id": -9, "id": 42}}})
				case "/method/video.save":
					videos.Add(1)
					reply(map[string]any{"response": map[string]any{"upload_url": uploadURL("/video"), "owner_id": -9, "video_id": 43}})
				case "/video":
					videoTransfers.Add(1)
					part, header, err := r.FormFile("video_file")
					if err != nil {
						t.Errorf("missing video_file: %v", err)
						return
					}
					data, readErr := io.ReadAll(part)
					part.Close()
					if readErr != nil || header.Filename != "audio_38.mp4" || http.DetectContentType(data) != "video/mp4" {
						t.Errorf("invalid MP4 upload: filename=%q bytes=%d err=%v", header.Filename, len(data), readErr)
					}
					reply(map[string]int{"video_id": 43})
				default:
					t.Errorf("unplanned API method %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			original := http.DefaultTransport
			http.DefaultTransport = localVKTransport{target: target, transport: transport, shouldStall: func(path string) bool {
				return path == "/file" && transfers.Load() < tc.timeouts || path == "/method/docs.save" && tc.saveStall
			}}
			defer func() { http.DefaultTransport = original }()

			log := &audioUploadLog{}
			client := vk.NewClient(vk.StaticToken("local-token"), ratelimiter.New(100), log)
			state := &commentMediaState{receipts: map[string]string{"37:0": "photo-9_11"}}
			downloader := &audioCommentDownload{file: voice}
			post := &domain.Post{ID: 10, VKGroupID: 9}
			newService := func() *MigrationService {
				return &MigrationService{tgClient: downloader, vkClient: client, cfg: &config.Config{RetryMaxAttempts: 3}, log: log}
			}
			svc := newService()
			var attachments []string
			err = svc.retryOperation(ctx, func() error {
				var err error
				attachments, err = svc.commentAttachments(ctx, state, post, &domain.Comment{ID: 345, TelegramMessageID: 38, TelegramMediaThreadID: 40})
				return err
			})

			switch {
			case tc.saveStall:
				if !errors.Is(err, repository.ErrVKUploadPending) {
					t.Fatalf("ambiguous save error = %v", err)
				}
				_, restartedErr := newService().commentAttachments(t.Context(), state, post, &domain.Comment{ID: 345, TelegramMessageID: 38, TelegramMediaThreadID: 40})
				if !errors.Is(restartedErr, repository.ErrVKUploadPending) {
					t.Fatalf("restart error = %v", restartedErr)
				}
			case tc.cancel:
				if _, exists := state.receipts["38:0"]; !errors.Is(err, context.Canceled) || exists {
					t.Fatalf("cancellation error=%v, unresolved slot=%t", err, exists)
				}
			default:
				if err != nil || !slices.Equal(attachments, []string{tc.want}) || state.receipts["38:0"] != tc.want {
					t.Fatalf("attachments=%v receipts=%v err=%v", attachments, state.receipts, err)
				}
			}
			diagnostics := log.messages.String() + fmt.Sprint(err)
			if strings.Contains(diagnostics, secret) || strings.Contains(diagnostics, "local-token") {
				t.Fatal("credentials in logs or propagated error")
			}
			if transfers.Load() != tc.transfers || servers.Load() != tc.transfers || saves.Load() != tc.saves ||
				videos.Load() != tc.videos || videoTransfers.Load() != tc.videos || downloader.downloads != 1 || state.receipts["37:0"] != "photo-9_11" {
				t.Fatalf("gets=%d transfers=%d docs.save=%d video.save=%d videos uploaded=%d downloads=%d receipts=%v",
					servers.Load(), transfers.Load(), saves.Load(), videos.Load(), videoTransfers.Load(), downloader.downloads, state.receipts)
			}
		})
	}
}
