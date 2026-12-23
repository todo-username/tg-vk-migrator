package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func wallGIFFixture(t *testing.T) []byte {
	t.Helper()
	palette := color.Palette{color.Transparent, color.RGBA{R: 255, A: 255}}
	first := image.NewPaletted(image.Rect(0, 0, 32, 48), palette)
	second := image.NewPaletted(first.Bounds(), palette)
	first.SetColorIndex(1, 2, 1)
	second.SetColorIndex(3, 4, 1)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{first, second}, Delay: []int{9, 17}}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWallGIFPublishesOriginalDocument(t *testing.T) {
	for _, caption := range []string{"", "caption"} {
		t.Run("caption="+caption, func(t *testing.T) {
			data := wallGIFFixture(t)
			var mu sync.Mutex
			var calls []string
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/method/docs.getWallUploadServer":
					if r.FormValue("group_id") != "9" {
						t.Error("wrong document group")
					}
					publicationJSON(t, w, map[string]any{"response": map[string]string{"upload_url": "http://" + r.Host + "/gif"}})
				case "/gif":
					part, header, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					defer part.Close()
					got, err := io.ReadAll(part)
					if err != nil || header.Filename != "animation.gif" || header.Header.Get("Content-Type") != "image/gif" || !bytes.Equal(data, got) {
						t.Errorf("original GIF not uploaded intact: name=%q err=%v equal=%t", header.Filename, err, bytes.Equal(data, got))
					}
					publicationJSON(t, w, map[string]string{"file": "receipt"})
				case "/method/docs.save":
					if r.FormValue("file") != "receipt" {
						t.Error("document save did not use the upload receipt")
					}
					publicationJSON(t, w, map[string]any{"response": map[string]any{"type": "doc", "doc": map[string]any{"owner_id": -9, "id": 42, "access_key": "fresh-key"}}})
				case "/method/wall.post":
					if r.FormValue("guid") != "stateful-guid" || r.FormValue("message") != caption || r.FormValue("attachments") != "doc-9_42_fresh-key" {
						t.Errorf("unexpected publication: %s %q %q", r.FormValue("guid"), r.FormValue("message"), r.FormValue("attachments"))
					}
					publicationJSON(t, w, map[string]any{"response": map[string]int{"post_id": 409}})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			database := &roundPostSQL{t: t, guid: "stateful-guid"}
			db := sql.OpenDB(roundPostConnector{conn: database})
			defer db.Close()
			media := &postMediaState{media: domain.Media{ID: 1, TelegramMessageID: 22, TelegramFileType: domain.MediaTypeAnimation}}
			downloads := 0
			tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
				downloads++
				return &telegram.DownloadedFile{Type: domain.MediaTypeAnimation, FileName: "animation.gif", Data: data}, nil
			}}
			repo := &MockCommentRepository{}
			repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
				return repo, func() {}, nil
			}
			newService := func() *MigrationService {
				return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
					commentRepo: repo, cfg: &config.Config{}, log: log}
			}
			post := domain.Post{ID: 7, TelegramMessageID: 22, VKGroupID: 9, MediaCount: 1, Text: caption}

			err := newService().migratePost(t.Context(), &post)
			resumed := domain.Post{ID: post.ID, TelegramMessageID: post.TelegramMessageID, VKGroupID: post.VKGroupID,
				VKPostID: database.vkPostID, MediaCount: 1, Text: caption}
			resumeErr := newService().migratePost(t.Context(), &resumed)

			mu.Lock()
			defer mu.Unlock()
			want := []string{"/method/docs.getWallUploadServer", "/gif", "/method/docs.save", "/method/wall.post"}
			if err != nil || resumeErr != nil || downloads != 1 || !database.completed ||
				media.media.VKAttachmentID != "-9_42_fresh-key" || media.media.VKAttachmentType != "doc" ||
				!slices.Equal(calls, want) || (strings.Contains(log.messages.String(), "receipt") || strings.Contains(log.messages.String(), "fresh-key")) {
				t.Fatalf("migration=%v resume=%v completed=%t downloads=%d media=%+v calls=%v", err, resumeErr, database.completed, downloads, media.media, calls)
			}
		})
	}
}

type wallAnimationMediaState struct {
	postMediaState
	extra []*domain.Media
}

func (s *wallAnimationMediaState) GetByPostID(ctx context.Context, postID int64) ([]*domain.Media, error) {
	media, err := s.postMediaState.GetByPostID(ctx, postID)
	return append(media, s.extra...), err
}

func (s *wallAnimationMediaState) BeginMediaUpload(ctx context.Context, id int64, kind, attachment string) error {
	if id != s.media.ID || kind != s.media.VKAttachmentType || attachment != s.media.VKAttachmentID {
		return errors.New("wrong media row or stale attachment")
	}
	return s.postMediaState.BeginMediaUpload(ctx, id, kind, attachment)
}

func (s *wallAnimationMediaState) CancelMediaUpload(context.Context, int64) error {
	s.pending = false
	return nil
}

func (s *wallAnimationMediaState) SaveDocumentAccessKey(_ context.Context, id int64, oldID, newID string) error {
	if id != s.media.ID || oldID != s.media.VKAttachmentID || s.pending {
		return errors.New("document receipt changed")
	}
	s.media.VKAttachmentID = newID
	return nil
}

func TestWallGIFFallbackHonorsVKPublicationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, failure                        string
		mixed                                bool
		wantCalls                            string
		wantKind                             string
		completed, postPending, mediaPending bool
	}{
		{name: "wall refuses single GIF", failure: "wall GIF", wantCalls: "server upload save wall video bytes ready wall", wantKind: "video", completed: true},
		{name: "mixed post restarts after saving fallback MP4", failure: "wall GIF", mixed: true, wantCalls: "server upload save wall wall video bytes ready wall ready ready wall", wantKind: "video", completed: true},
		{name: "temporary transfer then explicit refusal", failure: "transfer GIF", wantCalls: "server upload server upload video bytes ready wall", wantKind: "video", completed: true},
		{name: "temporary transfer then success", failure: "transfer temporary", wantCalls: "server upload server upload save wall", wantKind: "doc", completed: true},
		{name: "explicit docs.save format refusal", failure: "save GIF", wantCalls: "server upload save video bytes ready wall", wantKind: "video", completed: true},
		{name: "ambiguous docs.save", failure: "save unknown", wantCalls: "server upload save", mediaPending: true},
		{name: "ambiguous wall.post", failure: "wall unknown", wantCalls: "server upload save wall", wantKind: "doc", postPending: true},
		{name: "ambiguous fallback video.save", failure: "video unknown", wantCalls: "server upload save wall video", wantKind: "doc", mediaPending: true},
		{name: "generic parameter rejection", failure: "wall parameter", wantCalls: "server upload save wall lookup", wantKind: "doc"},
		{name: "wall permission failure", failure: "wall permission", wantCalls: "server upload save wall", wantKind: "doc"},
		{name: "upload authorization failure", failure: "transfer auth", wantCalls: "server upload server upload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := wallGIFFixture(t)
			var mu sync.Mutex
			var calls, payloads, guids []string
			uploads := 0
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				response := func(value any) { publicationJSON(t, w, map[string]any{"response": value}) }
				refuse := func(code int, msg string) {
					publicationJSON(t, w, map[string]any{"error": map[string]any{"error_code": code, "error_msg": msg}})
				}
				switch r.URL.Path {
				case "/method/docs.getWallUploadServer":
					calls = append(calls, "server")
					response(map[string]string{"upload_url": "http://" + r.Host + "/gif?signature=secret-value"})
				case "/gif":
					calls = append(calls, "upload")
					uploads++
					if tc.failure == "transfer auth" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if (tc.failure == "transfer GIF" || tc.failure == "transfer temporary") && uploads == 1 {
						w.WriteHeader(http.StatusGatewayTimeout)
						return
					}
					if tc.failure == "transfer GIF" {
						w.WriteHeader(http.StatusUnsupportedMediaType)
						return
					}
					publicationJSON(t, w, map[string]string{"file": "receipt"})
				case "/method/docs.save":
					calls = append(calls, "save")
					if tc.failure == "save unknown" {
						refuse(10, "internal error")
						return
					}
					if tc.failure == "save GIF" {
						refuse(105, "wrong_gif_file")
						return
					}
					response(map[string]any{"type": "doc", "doc": map[string]int{"owner_id": -9, "id": 42}})
				case "/method/docs.getById":
					calls = append(calls, "lookup")
					response([]map[string]any{{"owner_id": -9, "id": 42, "ext": "gif"}})
				case "/method/video.get":
					calls = append(calls, "ready")
					response(map[string]any{"items": []map[string]any{{"owner_id": -9, "id": 43, "player": "https://vk.example/player"}}})
				case "/method/video.save":
					calls = append(calls, "video")
					if r.FormValue("wallpost") != "0" {
						t.Error("fallback video enabled automatic wall publishing")
					}
					if tc.failure == "video unknown" {
						refuse(10, "internal error")
						return
					}
					response(map[string]any{"upload_url": "http://" + r.Host + "/video", "owner_id": -9, "video_id": 43, "access_key": "safe-fixture"})
				case "/video":
					calls = append(calls, "bytes")
					part, header, err := r.FormFile("video_file")
					if err != nil {
						t.Error(err)
						return
					}
					defer part.Close()
					video, err := io.ReadAll(part)
					if err != nil || header.Filename != "animation.mp4" || http.DetectContentType(video) != "video/mp4" {
						t.Errorf("fallback is not an MP4: file=%q error=%v", header.Filename, err)
					}
					publicationJSON(t, w, map[string]int{"video_id": 43})
				case "/method/wall.post":
					calls = append(calls, "wall")
					payload := r.FormValue("attachments")
					payloads = append(payloads, payload)
					guids = append(guids, r.FormValue("guid"))
					if r.FormValue("message") != "" {
						t.Error("empty caption changed")
					}
					switch {
					case (tc.failure == "wall GIF" || tc.failure == "video unknown") && strings.HasPrefix(payload, "doc-"):
						refuse(100, "GIF attachments are not supported: doc-9_42 https://vk.test/?access_key=secret-value")
					case tc.mixed && len(guids) == 3:
						refuse(214, "wall service temporarily refused the request")
					case tc.failure == "wall unknown":
						refuse(10, "internal error")
					case tc.failure == "wall parameter":
						refuse(100, "parameter owner_id is invalid")
					case tc.failure == "wall permission":
						refuse(7, "unsupported GIF")
					default:
						response(map[string]int{"post_id": 409})
					}
				default:
					t.Errorf("unexpected API request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			media := &wallAnimationMediaState{postMediaState: postMediaState{media: domain.Media{
				ID: 1, TelegramMessageID: 22, TelegramFileType: domain.MediaTypeAnimation,
			}}}
			if tc.mixed {
				media.extra = []*domain.Media{
					{ID: 2, Status: domain.StatusCompleted, VKAttachmentType: "photo", VKAttachmentID: "-9_55"},
					{ID: 3, Status: domain.StatusCompleted, VKAttachmentType: "doc", VKAttachmentID: "-9_56", TelegramFileType: domain.MediaTypeDocument},
				}
			}
			dbState := &roundPostSQL{t: t, guid: "same-guid-for-both-formats"}
			db := sql.OpenDB(roundPostConnector{conn: dbState})
			defer db.Close()
			repo := &MockCommentRepository{}
			repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
				return repo, func() {}, nil
			}
			downloads := 0
			tg := &MockTGClient{DownloadMediaFunc: func(_ context.Context, _ int64, id, _ int, _ int64) (*telegram.DownloadedFile, error) {
				if id != 22 {
					t.Fatalf("re-downloaded unrelated media %d", id)
				}
				downloads++
				if tc.mixed && downloads == 2 {
					return nil, errors.New("Telegram source briefly unavailable")
				}
				return &telegram.DownloadedFile{Type: domain.MediaTypeAnimation, FileName: "animation.gif", Data: data}, nil
			}}
			newService := func() *MigrationService {
				return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
					commentRepo: repo, cfg: &config.Config{RetryMaxAttempts: 2}, log: log}
			}
			post := domain.Post{ID: 7, TelegramMessageID: 22, VKGroupID: 9, MediaCount: 1 + len(media.extra)}

			err := newService().migratePost(t.Context(), &post)
			if tc.mixed {
				if err == nil || !strings.Contains(err.Error(), "Telegram source briefly unavailable") ||
					media.pending || media.media.Status != domain.StatusCompleted || media.media.VKAttachmentType != "doc" {
					t.Fatalf("failed to keep GIF after source fetch error: media=%+v err=%v", media, err)
				}
				err = newService().migratePost(t.Context(), &post)
				if err == nil || media.pending || media.media.VKAttachmentType != "video" || dbState.pending {
					t.Fatalf("failed to preserve MP4 before retrying wall.post: media=%+v err=%v", media, err)
				}
				err = newService().migratePost(t.Context(), &post)
			}
			if tc.mediaPending || tc.postPending {
				if retry := newService().migratePost(t.Context(), &post); retry == nil {
					t.Fatal("restart did not stop unresolved operation")
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if (err == nil) != tc.completed || dbState.completed != tc.completed || media.media.VKAttachmentType != tc.wantKind ||
				dbState.pending != tc.postPending || media.pending != tc.mediaPending || strings.Join(calls, " ") != tc.wantCalls {
				t.Fatalf("err=%v completed=%t post pending=%t media pending=%t kind=%q calls=%v", err, dbState.completed, dbState.pending, media.pending, media.media.VKAttachmentType, calls)
			}
			for i, guid := range guids {
				if guid != dbState.guid {
					t.Errorf("wall attempt %d changed GUID to %q", i, guid)
				}
			}
			if tc.failure == "wall GIF" {
				suffix := ""
				if tc.mixed {
					suffix = ",photo-9_55,doc-9_56"
				}
				want := []string{"doc-9_42" + suffix, "video-9_43_safe-fixture" + suffix}
				if tc.mixed {
					want = []string{want[0], want[0], want[1], want[1]}
				}
				if !slices.Equal(payloads, want) {
					t.Errorf("fallback attachments = %v", payloads)
				}
			}
			if strings.Contains(log.messages.String(), "secret-value") || strings.Contains(log.messages.String(), "safe-fixture") {
				t.Fatal("upload credential leaked")
			}
		})
	}
}

func TestWallAnimationAndStickerFormatsOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, sourceType, mime, fileName, wantKind string
	}{
		{"MP4 animation", domain.MediaTypeAnimation, "video/mp4", "animation.gif.mp4", "doc"},
		{"WebM sticker", domain.MediaTypeAnimation, "video/webm", "sticker.webm", "doc"},
		{"TGS sticker", domain.MediaTypeTGS, "application/x-tgsticker", "sticker.tgs", "doc"},
		{"static WebP sticker", domain.MediaTypePhoto, "image/webp", "sticker.webp", "photo"},
		{"ordinary video", domain.MediaTypeVideo, "video/webm", "video.webm", "video"},
		{"round video", domain.MediaTypeVideo, "video/mp4", "round.mp4", "video"},
		{"comment GIF", domain.MediaTypeAnimation, "image/gif", "animation.gif", "doc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("ffmpeg"); err != nil {
				t.Skip("ffmpeg unavailable")
			}
			var data []byte
			var err error
			switch tc.mime {
			case "video/mp4":
				data, err = exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=32x48:r=20:d=0.3",
					"-vf", "setsar=2", "-c:v", "libx264", "-f", "mp4", "-movflags", "frag_keyframe+empty_moov", "pipe:1").Output()
			case "video/webm":
				data, err = exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=black@0:s=32x48:r=20:d=0.3,format=yuva420p",
					"-c:v", "libvpx-vp9", "-f", "webm", "pipe:1").Output()
			case "application/x-tgsticker":
				if _, err := exec.LookPath("lottieconverter"); err != nil {
					t.Skip("lottieconverter unavailable")
				}
				data = tgsAnimationFixture(t)
			case "image/webp":
				data, err = base64.StdEncoding.DecodeString("UklGRjwAAABXRUJQVlA4IDAAAADQAQCdASoQABAAAgA0JaACdLoB+AADsAD+8Oj3/yC5YXXI1/8gP+QH/ID/+PIAAAA=")
			case "image/gif":
				data = wallGIFFixture(t)
			}
			if err != nil {
				t.Fatal(err)
			}
			source := &telegram.DownloadedFile{Type: tc.sourceType, MimeType: tc.mime, FileName: tc.fileName, Data: data}
			var mu sync.Mutex
			var calls []string
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path)
				response := func(result any) { publicationJSON(t, w, map[string]any{"response": result}) }
				switch r.URL.Path {
				case "/method/docs.getWallUploadServer", "/method/photos.getWallUploadServer", "/method/video.save":
					response(map[string]any{"upload_url": "http://" + r.Host + "/file", "owner_id": -9, "video_id": 42})
				case "/file":
					field := map[string]string{"doc": "file", "photo": "photo", "video": "video_file"}[tc.wantKind]
					part, header, err := r.FormFile(field)
					if err != nil {
						t.Errorf("missing %s: %v", field, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					defer part.Close()
					payload, err := io.ReadAll(part)
					if err != nil {
						t.Error(err)
						return
					}
					switch tc.wantKind {
					case "doc":
						if !strings.HasSuffix(header.Filename, ".gif") || header.Header.Get("Content-Type") != "image/gif" {
							t.Errorf("GIF request has filename %q and headers %v", header.Filename, header.Header)
						}
						frames, err := gif.DecodeAll(bytes.NewReader(payload))
						if err != nil || len(frames.Image) < 2 {
							t.Errorf("invalid animated GIF: %v", err)
						} else if tc.mime == "video/mp4" || tc.mime == "video/webm" {
							width := 32
							if tc.mime == "video/mp4" {
								width = 64 // У тестового MP4 соотношение сторон пикселя 2:1.
							}
							if frames.Config.Width != width || frames.Config.Height != 48 || len(frames.Image) != 6 {
								t.Errorf("GIF dimensions or frame count changed: %+v, frames=%d", frames.Config, len(frames.Image))
							}
							var duration int
							for _, delay := range frames.Delay {
								duration += delay
							}
							if duration != 30 {
								t.Errorf("GIF duration = %d centiseconds, want 30", duration)
							}
							if tc.mime == "video/webm" {
								if _, _, _, alpha := frames.Image[0].At(0, 0).RGBA(); alpha != 0 {
									t.Error("WebM transparency was lost")
								}
							}
						}
						if tc.name == "comment GIF" && !bytes.Equal(payload, data) {
							t.Error("comment GIF payload changed")
						}
						publicationJSON(t, w, map[string]string{"file": "receipt"})
					case "photo":
						if _, err := png.Decode(bytes.NewReader(payload)); err != nil || header.Filename != "sticker.png" {
							t.Errorf("static sticker upload: %q, err=%v", header.Filename, err)
						}
						publicationJSON(t, w, map[string]any{"server": 1, "photo": "photo-receipt", "hash": "hash"})
					case "video":
						if !bytes.Equal(payload, data) || header.Filename != source.FileName {
							t.Error("ordinary or round video was re-encoded")
						}
						publicationJSON(t, w, map[string]int{"video_id": 42})
					}
				case "/method/docs.save":
					if r.FormValue("file") != "receipt" {
						t.Error("document receipt changed")
					}
					response(map[string]any{"type": "doc", "doc": map[string]int{"owner_id": -9, "id": 42}})
				case "/method/photos.saveWallPhoto":
					response([]map[string]int{{"owner_id": -9, "id": 42}})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			media := &postMediaState{media: domain.Media{ID: 1, TelegramMessageID: 22, TelegramFileType: tc.sourceType}}
			tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
				return source, nil
			}}
			svc := &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, cfg: &config.Config{}, log: log}
			want := tc.wantKind + "-9_42"
			var attached []string
			if tc.name == "comment GIF" {
				repo := &commentMediaState{receipts: make(map[string]string)}
				result, err := svc.commentMediaAttachment(t.Context(), repo, 9, 1, "22:0", func() (*telegram.DownloadedFile, error) {
					return prepareUploadPhoto(t.Context(), source)
				})
				if err != nil || result != want || repo.receipts["22:0"] != want {
					t.Fatalf("comment media = %q, receipts=%v, error=%v", result, repo.receipts, err)
				}
				attached = []string{result}
			} else {
				attached, _, err = svc.processMedia(t.Context(), &domain.Post{ID: 7, VKGroupID: 9, MediaCount: 1})
				if media.media.VKAttachmentType+media.media.VKAttachmentID != want || media.pending {
					t.Fatalf("unexpected stored media: %+v", media)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			wantCalls := map[string][]string{
				"doc":   {"/method/docs.getWallUploadServer", "/file", "/method/docs.save"},
				"photo": {"/method/photos.getWallUploadServer", "/file", "/method/photos.saveWallPhoto"},
				"video": {"/method/video.save", "/file"},
			}[tc.wantKind]
			if err != nil || !slices.Equal(attached, []string{want}) || !slices.Equal(calls, wantCalls) {
				t.Fatalf("attachments=%v calls=%v err=%v", attached, calls, err)
			}
		})
	}
}

func TestResumeSavedWallGIFWithAccessKey(t *testing.T) {
	const bareID = "-210012341_700012351"
	const key = "test-key-not-for-log"
	const attachmentError = "One of the parameters specified was missing or invalid: attachments"
	for _, outcome := range []string{"success", "unknown", "gif refusal", "contextual", "contextual no key",
		"already keyed", "lookup access denied", "missing document", "wrong document", "unknown format",
		"wall access denied", "parameter access denied", "other parameter", "multiple attachments", "ordinary document", "release failed"} {
		t.Run(outcome, func(t *testing.T) {
			var mu sync.Mutex
			var calls, payloads, guids []string
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path)
				response := func(value any) { publicationJSON(t, w, map[string]any{"response": value}) }
				refuse := func(code int, msg string) {
					publicationJSON(t, w, map[string]any{"error": map[string]any{"error_code": code, "error_msg": msg}})
				}
				switch r.URL.Path {
				case "/method/docs.getById":
					if r.FormValue("docs") != bareID {
						t.Error("did not read saved GIF identity")
					}
					doc := map[string]any{"owner_id": -210012341, "id": 700012351, "ext": "gif", "access_key": key}
					switch outcome {
					case "lookup access denied":
						refuse(15, "Access denied")
						return
					case "missing document":
						response([]any{})
						return
					case "wrong document":
						doc["id"] = 708480252
					case "unknown format":
						delete(doc, "ext")
					case "contextual no key", "parameter access denied", "other parameter", "multiple attachments":
						delete(doc, "access_key")
					}
					response([]map[string]any{doc})
				case "/method/wall.post":
					attachment := r.FormValue("attachments")
					payloads = append(payloads, attachment)
					guids = append(guids, r.FormValue("guid"))
					if r.FormValue("owner_id") != "-210012341" || r.FormValue("from_group") != "1" || r.FormValue("message") != "" {
						t.Error("invalid wall parameters")
					}
					switch attachment {
					case "doc" + bareID, "doc" + bareID + ",photo-210012341_9":
						switch outcome {
						case "contextual", "contextual no key", "lookup access denied", "missing document", "wrong document", "unknown format",
							"multiple attachments", "ordinary document", "release failed":
							refuse(100, attachmentError)
						case "wall access denied":
							refuse(15, "Access denied: attachments")
						case "parameter access denied":
							refuse(100, "Access denied: attachments")
						case "other parameter":
							refuse(100, "One of the parameters specified was missing or invalid: owner_id")
						default:
							refuse(100, "Invalid attachments: access key is required; access_key="+key+" https://example.test/?sig=private-url")
						}
					case "doc" + bareID + "_" + key:
						switch outcome {
						case "unknown":
							refuse(10, "internal server error")
						case "gif refusal":
							refuse(100, "GIF attachments are not supported: "+attachment)
						case "contextual", "already keyed":
							refuse(100, attachmentError)
						default:
							response(map[string]int{"post_id": 510})
						}
					case "video-210012341_7":
						response(map[string]int{"post_id": 510})
					default:
						t.Error("unexpected attachment")
					}
				case "/method/video.get":
					response(map[string]any{"items": []map[string]any{{"owner_id": -210012341, "id": 7, "player": "https://vk.example/player"}}})
				case "/method/video.save":
					if outcome != "gif refusal" && outcome != "contextual" && outcome != "contextual no key" && outcome != "already keyed" || r.FormValue("wallpost") != "0" {
						t.Error("unexpected fallback video.save")
					}
					response(map[string]any{"owner_id": -210012341, "video_id": 7, "upload_url": "http://" + r.Host + "/video"})
				case "/video":
					publicationJSON(t, w, map[string]int{"video_id": 7})
				default:
					t.Errorf("unexpected request, possibly re-uploading a saved GIF: %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			dbState := &roundPostSQL{t: t, guid: "unchanged-post-16-guid"}
			if outcome == "release failed" {
				dbState.cancelError = errors.New("publication reservation could not be released")
			}
			db := sql.OpenDB(roundPostConnector{conn: dbState})
			defer db.Close()
			media := &wallAnimationMediaState{postMediaState: postMediaState{media: domain.Media{
				ID: 56, TelegramMessageID: 118, TelegramFileType: domain.MediaTypeAnimation,
				Status: domain.StatusCompleted, VKAttachmentType: "doc", VKAttachmentID: bareID,
			}}}
			switch outcome {
			case "already keyed":
				media.media.VKAttachmentID += "_" + key
			case "ordinary document":
				media.media.TelegramFileType = domain.MediaTypeDocument
			case "multiple attachments":
				media.extra = []*domain.Media{{ID: 57, Status: domain.StatusCompleted, VKAttachmentType: "photo", VKAttachmentID: "-210012341_9"}}
			}
			repo := &MockCommentRepository{}
			repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
				return repo, func() {}, nil
			}
			downloads := 0
			tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
				downloads++
				return &telegram.DownloadedFile{Type: domain.MediaTypeAnimation, FileName: "animation.gif", Data: wallGIFFixture(t)}, nil
			}}
			newService := func() *MigrationService {
				return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
					commentRepo: repo, cfg: &config.Config{}, log: log}
			}
			post := domain.Post{ID: 16, TelegramMessageID: 118, VKGroupID: 210012341, MediaCount: 1 + len(media.extra)}

			err := newService().migratePost(t.Context(), &post)

			post.VKPostID = dbState.vkPostID
			success := outcome == "success" || outcome == "gif refusal" || outcome == "contextual" || outcome == "contextual no key" || outcome == "already keyed"
			pending := outcome == "unknown" || outcome == "release failed"
			var resumed error
			if success || pending {
				resumed = newService().migratePost(t.Context(), &post)
			}

			mu.Lock()
			defer mu.Unlock()
			wantCalls := []string{"/method/wall.post", "/method/docs.getById", "/method/wall.post"}
			wantPayloads := []string{"doc" + bareID, "doc" + bareID + "_" + key}
			wantID, wantDownloads := bareID+"_"+key, 0
			switch outcome {
			case "contextual no key":
				wantCalls = wantCalls[:2]
				wantPayloads = wantPayloads[:1]
			case "already keyed":
				wantCalls = wantCalls[:2]
				wantPayloads = wantPayloads[1:]
			case "lookup access denied", "missing document", "wrong document", "unknown format", "parameter access denied", "other parameter", "multiple attachments":
				wantCalls = wantCalls[:2]
				wantPayloads = wantPayloads[:1]
				wantID = bareID
			case "wall access denied", "ordinary document", "release failed":
				wantCalls = wantCalls[:1]
				wantPayloads = wantPayloads[:1]
				wantID = bareID
			}
			if outcome == "multiple attachments" {
				wantPayloads[0] += ",photo-210012341_9"
			}
			if outcome == "gif refusal" || outcome == "contextual" || outcome == "contextual no key" || outcome == "already keyed" {
				wantCalls = append(wantCalls, "/method/video.save", "/video", "/method/video.get", "/method/wall.post")
				wantPayloads = append(wantPayloads, "video-210012341_7")
				wantID, wantDownloads = "-210012341_7", 1
			}
			if (err == nil) != success || (resumed != nil) != pending || dbState.pending != pending ||
				dbState.completed != success || media.media.VKAttachmentID != wantID || downloads != wantDownloads ||
				!slices.Equal(calls, wantCalls) || !slices.Equal(payloads, wantPayloads) {
				t.Fatalf("migration=%v resume=%v completed=%t pending=%t downloads=%d calls=%v", err, resumed, dbState.completed, dbState.pending, downloads, calls)
			}
			for _, guid := range guids {
				if guid != dbState.guid {
					t.Error("GUID changed")
				}
			}
			if strings.Contains(log.messages.String(), key) || strings.Contains(log.messages.String(), "private-url") {
				t.Fatal("VK credentials leaked")
			}
		})
	}
}
