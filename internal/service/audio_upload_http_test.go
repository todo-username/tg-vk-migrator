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
		name           string
		timeouts       int32
		status         int
		redirect       int
		invalidURL     bool
		wantError      string
		videoSaveStall bool
		transferError  string
		emptyReceipt   bool
		saveStall      bool
		cancel         bool
		want           string
		transfers      int32
		saves          int32
		videos         int32
	}{
		{name: "one preliminary timeout then document success", timeouts: 1, want: "doc-9_42", transfers: 2, saves: 1},
		{name: "bounded retries then MP4 fallback", timeouts: 2, want: "video-9_43", transfers: 2, videos: 1},
		{name: "HTTP 504 falls back", status: http.StatusGatewayTimeout, want: "video-9_43", transfers: 1, videos: 1},
		{name: "HTTP 405 falls back and stores access key", status: http.StatusMethodNotAllowed, want: "video-9_43_fixture_key", transfers: 1, videos: 1},
		{name: "upload refusal code 0 falls back", transferError: "fixture-refusal", want: "video-9_43", transfers: 1, videos: 1},
		{name: "missing receipt falls back", emptyReceipt: true, want: "video-9_43", transfers: 1, videos: 1},
		{name: "302 cannot rewrite upload POST to GET", redirect: http.StatusFound, want: "video-9_43", transfers: 1, videos: 1},
		{name: "307 preserves upload POST", redirect: http.StatusTemporaryRedirect, want: "doc-9_42", transfers: 1, saves: 1},
		{name: "upload authorization is reported", status: http.StatusUnauthorized, wantError: "HTTP 401", transfers: 1},
		{name: "invalid upload URL is reported", invalidURL: true, wantError: "invalid document upload URL"},
		{name: "ambiguous video.save blocks restart", status: http.StatusGatewayTimeout, videoSaveStall: true, transfers: 1, videos: 1},
		{name: "ambiguous docs.save blocks restart", saveStall: true, transfers: 1, saves: 1},
		{name: "parent cancellation during preliminary transfer", cancel: true, transfers: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var transfers, servers, redirects, saves, videos, videoTransfers atomic.Int32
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
					endpoint := uploadURL("/file")
					if tc.invalidURL {
						endpoint = "/relative?signature=" + secret
					}
					reply(map[string]any{"response": map[string]any{"upload_url": endpoint}})
				case "/file", "/redirect-target":
					var attempt int32
					if r.URL.Path == "/file" {
						attempt = transfers.Add(1)
					} else {
						redirects.Add(1)
					}
					if r.Method != http.MethodPost {
						t.Errorf("document transfer changed to %s", r.Method)
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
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
					if tc.cancel || attempt > 0 && attempt <= tc.timeouts {
						<-r.Context().Done()
						return
					}
					switch {
					case tc.redirect != 0 && r.URL.Path == "/file":
						http.Redirect(w, r, uploadURL("/redirect-target"), tc.redirect)
						return
					case tc.status != 0:
						w.WriteHeader(tc.status)
						return
					case tc.transferError != "":
						reply(map[string]any{"error": tc.transferError, "error_code": 0})
						return
					case tc.emptyReceipt:
						reply(map[string]string{})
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
					if r.FormValue("group_id") != "9" {
						t.Error("wrong video group")
					}
					if tc.videoSaveStall {
						<-r.Context().Done()
						return
					}
					data := map[string]any{"upload_url": uploadURL("/video"), "owner_id": -9, "video_id": 43}
					if tc.status == http.StatusMethodNotAllowed {
						data["access_key"] = "fixture_key"
					}
					reply(map[string]any{"response": data})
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
				return path == "/file" && transfers.Load() < tc.timeouts || path == "/method/docs.save" && tc.saveStall || path == "/method/video.save" && tc.videoSaveStall
			}}
			defer func() { http.DefaultTransport = original }()

			log := &audioUploadLog{}
			client := vk.NewClient(vk.StaticToken("local-token"), ratelimiter.New(100), log)
			state := &commentMediaState{receipts: map[string]string{"37:0": "photo-9_11"}}
			var savedAttachment string
			state.SaveAttachmentFunc = func(_ context.Context, _ int64, attachment string) error {
				savedAttachment = attachment
				return nil
			}
			downloader := &audioCommentDownload{file: voice}
			post := &domain.Post{ID: 10, VKGroupID: 9}
			newService := func() *MigrationService {
				attempts := 5
				if tc.wantError != "" {
					attempts = 1
				}
				return &MigrationService{tgClient: downloader, vkClient: client, cfg: &config.Config{RetryMaxAttempts: attempts}, log: log}
			}
			svc := newService()
			var attachments []string
			err = svc.retryOperation(ctx, func() error {
				var err error
				attachments, err = svc.commentAttachments(ctx, state, post, &domain.Comment{ID: 345, TelegramMessageID: 38, TelegramMediaThreadID: 40})
				return err
			})

			switch {
			case tc.saveStall || tc.videoSaveStall:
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
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || errors.Is(err, vk.ErrDocumentTransfer) {
					t.Fatalf("expected %q without fallback, got %v", tc.wantError, err)
				}
			default:
				if err != nil || !slices.Equal(attachments, []string{tc.want}) || state.receipts["38:0"] != tc.want {
					t.Fatalf("attachments=%v receipts=%v err=%v", attachments, state.receipts, err)
				}
				resumed, err := newService().commentAttachments(t.Context(), state, post, &domain.Comment{
					ID: 345, TelegramMessageID: 38, TelegramMediaThreadID: 40, VKAttachment: savedAttachment,
				})
				if err != nil || !slices.Equal(resumed, []string{tc.want}) {
					t.Fatalf("restart attachments=%v err=%v", resumed, err)
				}
			}
			diagnostics := log.messages.String() + fmt.Sprint(err)
			if strings.Contains(diagnostics, secret) || strings.Contains(diagnostics, "local-token") || strings.Contains(diagnostics, "fixture_key") {
				t.Fatal("credentials in logs or propagated error")
			}
			wantServers, wantVideoTransfers := tc.transfers, tc.videos
			if tc.invalidURL {
				wantServers++
			}
			if tc.videoSaveStall {
				wantVideoTransfers = 0
			}
			if (redirects.Load() == 1) != (tc.redirect == http.StatusTemporaryRedirect) {
				t.Fatalf("unexpected redirected requests: %d", redirects.Load())
			}
			if transfers.Load() != tc.transfers || servers.Load() != wantServers || saves.Load() != tc.saves ||
				videos.Load() != tc.videos || videoTransfers.Load() != wantVideoTransfers || downloader.downloads != 1 || state.receipts["37:0"] != "photo-9_11" {
				t.Fatalf("gets=%d transfers=%d docs.save=%d video.save=%d videos uploaded=%d downloads=%d receipts=%v",
					servers.Load(), transfers.Load(), saves.Load(), videos.Load(), videoTransfers.Load(), downloader.downloads, state.receipts)
			}
		})
	}
}
