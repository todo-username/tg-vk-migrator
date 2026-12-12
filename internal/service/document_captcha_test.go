package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

func TestDocumentCaptchaPersistsAndResumesWithoutMultipart(t *testing.T) {
	for _, outcome := range []string{"success", "refresh success", "refresh challenge", "refresh lost", "refresh rejected", "browser", "browser repeat", "browser lost", "browser expired", "expired", "lost", "verify unavailable", "db failure", "verify users.get CAPTCHA", "verify docs.getById CAPTCHA", "legacy"} {
		t.Run(outcome, func(t *testing.T) {
			testDocumentCaptcha(t, outcome)
		})
	}
}

func TestAdoptDocumentGIF(t *testing.T) {
	for _, outcome := range []string{"success", "wrong owner", "wrong hash", "wrong slot", "wrong account",
		"wrong application", "rejected identity", "sent", "publication pending"} {
		t.Run(outcome, func(t *testing.T) { testDocumentCaptcha(t, "adopt "+outcome) })
	}
}

func testDocumentCaptcha(t *testing.T, outcome string) {
	t.Helper()
	const slot = "2917:0"
	const remixID = "18446744073709551615"
	adopt := strings.HasPrefix(outcome, "adopt ")
	refresh := strings.HasPrefix(outcome, "refresh")
	browser := refresh || strings.HasPrefix(outcome, "browser")
	const file = "private-upload-receipt"
	const title = "clip.gif"
	const body = "GIF89a-fixture"
	ctx := t.Context()
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	posts := repository.NewPostRepository(db)
	repo := repository.NewCommentRepository(db)
	post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 2791,
		Text: "post", Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 1469); err != nil {
		t.Fatal(err)
	}
	audioOnly := false
	if err := repo.Create(ctx, &domain.Comment{TelegramAudioOnly: &audioOnly, PostID: post.ID, TelegramMessageID: 2917,
		TelegramMediaThreadID: 2791, Text: "caption", Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("seed comment: %v", err)
	}
	id := rows[0].ID
	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	journal := NewDocumentJournal(keyPath)
	if outcome == "legacy" || refresh {
		if err := repo.BeginCommentMediaUpload(ctx, id, slot); err != nil {
			t.Fatal(err)
		}

		target := DocumentCaptchaTarget{Channel: 12, Group: 9, Post: post.ID, VKPost: 1469, Comment: id, TGPost: 2791, TGMedia: 2917}
		if _, err := ManageDocumentCaptcha(ctx, posts, repo, nil, journal, target, "show", ""); err == nil {
			t.Fatal("legacy operation claimed to have a checkpoint")
		}
		if _, err := ManageDocumentCaptcha(ctx, posts, repo, nil, journal, target, "rearm-legacy", ""); err != nil {
			t.Fatal(err)
		}
		if err := repo.BeginCommentMediaUpload(ctx, id, slot); err != nil {
			t.Fatal(err)
		}
		if _, err := ManageDocumentCaptcha(ctx, posts, repo, nil, journal, target, "rearm-legacy", ""); err == nil {
			t.Fatal("legacy override rearmed the same slot twice")
		}

		if !refresh {
			return
		}
		if err := repo.CancelCommentMediaUpload(ctx, id, slot); err != nil {
			t.Fatal(err)
		}
	}

	uploads, saves, creates := 0, 0, 0
	available := outcome != "verify unavailable"
	verificationCaptcha := outcome == "verify users.get CAPTCHA" || outcome == "verify docs.getById CAPTCHA"
	owner := -9
	if outcome == "verify users.get CAPTCHA" {
		owner = 42
	}
	var verificationCalls int
	captcha := func(w http.ResponseWriter) {
		fmt.Fprint(w, `{"error":{"error_code":14,"captcha_sid":"read-sid","captcha_img":"https://api.vk.com/captcha.php?secret=read"}}`)
	}
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/docs.getWallUploadServer":
			fmt.Fprint(w, `{"response":{"upload_url":"https://photo.userapi.com/upload"}}`)
		case "/upload":
			uploads++
			fmt.Fprintf(w, `{"file":%q}`, file)
		case "/method/docs.save":
			saves++
			sealed, err := repo.ReadDocumentSave(ctx, id, slot)
			stored, readErr := journal.read(ctx, repo, 9, id, slot)
			if err != nil || readErr != nil || strings.Contains(sealed, file) || stored.Stage != "sent" ||
				stored.File != file || r.FormValue("file") != file || r.FormValue("title") != title {
				t.Fatalf("docs.save crossed boundary without a protected checkpoint: %v %v", err, readErr)
			}
			if refresh && saves == 2 {
				if !stored.RefreshUsed {
					t.Fatal("refresh attempt was not recorded before docs.save")
				}
				for _, field := range []string{"captcha_key", "captcha_sid", "success_token", "remixstlid"} {
					if _, present := r.Form[field]; present {
						t.Fatal("refresh sent stale CAPTCHA parameters")
					}
				}
				switch outcome {
				case "refresh lost":
					w.WriteHeader(http.StatusBadGateway)
				case "refresh rejected":
					fmt.Fprint(w, `{"error":{"error_code":105,"error_msg":"private-file-expired"}}`)
				case "refresh challenge":
					fmt.Fprintf(w, `{"error":{"error_code":14,"redirect_uri":"https://id.vk.ru/not_robot_captcha?session_token=fresh","remixstlid":%s}}`, remixID)
				default:
					fmt.Fprintf(w, `{"response":{"type":"doc","doc":{"owner_id":%d,"id":18}}}`, owner)
				}
				return
			}
			if browser {
				if saves > 1 && !(refresh && saves == 3 && r.FormValue("success_token") == "fixture-confirmation" &&
					r.FormValue("remixstlid") == remixID) && (saves != 2 || r.FormValue("success_token") != "fixture-confirmation" ||
					r.FormValue("remixstlid") != remixID || r.FormValue("captcha_key") != "") {
					t.Fatal("browser resume changed the original operation or used the wrong proof")
				}
				if saves == 1 || outcome == "browser repeat" {
					fmt.Fprintf(w, `{"error":{"error_code":14,"error_subcode":123,"captcha_img":"https://vk.ru/images/image_not_supported.png","redirect_uri":"https://id.vk.ru/not_robot_captcha?session_token=browser-%d","remixstlid":%s}}`, saves, remixID)
					return
				}

				if outcome == "browser lost" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}

				fmt.Fprintf(w, `{"response":{"type":"doc","doc":{"owner_id":%d,"id":18}}}`, owner)
				return
			}
			switch saves {
			case 1, 2:
				if saves == 2 && (r.FormValue("captcha_key") != "wrong" || r.FormValue("captcha_sid") != "sid-1") {
					t.Fatal("wrong-answer request did not use the first challenge")
				}
				fmt.Fprintf(w, `{"error":{"error_code":14,"error_msg":"private-upload-receipt","captcha_sid":"sid-%d","captcha_img":"https://api.vk.com/captcha.php?secret=%d"}}`, saves, saves)
			case 3:
				if r.FormValue("captcha_sid") != "sid-2" || r.FormValue("captcha_key") != "right" {
					t.Fatal("resume did not use the replacement challenge")
				}
				if outcome == "expired" {
					fmt.Fprint(w, `{"error":{"error_code":100,"error_msg":"expired file"}}`)
					return
				}
				if outcome == "lost" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				fmt.Fprintf(w, `{"response":{"type":"doc","doc":{"owner_id":%d,"id":18}}}`, owner)
			default:
				t.Fatal("docs.save was replayed")
			}
		case "/method/users.get":
			verificationCalls++
			if verificationCaptcha {
				captcha(w)
				return
			}
			fmt.Fprintf(w, `{"response":[{"id":%d}]}`, owner)
		case "/method/docs.getById":
			if outcome == "verify docs.getById CAPTCHA" {
				verificationCalls++
				if verificationCaptcha {
					captcha(w)
					return
				}
			}
			if !available {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			documentOwner := owner
			if outcome == "adopt wrong owner" {
				documentOwner--
			}
			fmt.Fprintf(w, `{"response":[{"owner_id":%d,"id":18,"title":%q,"size":%d,"type":3,"ext":"gif","url":"https://photo.userapi.com/doc"}]}`, documentOwner, title, len(body))
		case "/doc":
			if outcome == "adopt wrong hash" {
				fmt.Fprint(w, strings.Repeat("x", len(body)))
				return
			}
			fmt.Fprint(w, body)
		case "/method/wall.createComment":
			creates++
			if r.FormValue("attachments") != fmt.Sprintf("doc%d_18", owner) {
				t.Fatal("wrong document published")
			}
			fmt.Fprint(w, `{"response":{"comment_id":99}}`)
		case "/method/wall.getComment":
			fmt.Fprintf(w, `{"response":{"items":[{"id":99,"post_id":1469,"from_id":-9,"text":"caption","attachments":[{"type":"doc","doc":{"owner_id":%d,"id":18}}]}]}}`, owner)
		default:
			t.Fatalf("unexpected mock method %s", r.URL.Path)
		}
	})
	tg := &ninePhotoSource{}
	newClient := func() *vk.Client {
		limiter := ratelimiter.New(100)
		t.Cleanup(limiter.Stop)

		return vk.NewClient(vk.StaticToken("private-token"), limiter, nopLogger{})
	}
	svc := &MigrationService{tgClient: tg, vkClient: newClient(), postRepo: posts, commentRepo: repo,
		cfg: &config.Config{RetryMaxAttempts: 1}, log: nopLogger{}, documentJournal: journal}
	_, err = svc.commentMediaAttachment(ctx, repo, 9, id, slot, func() (*telegram.DownloadedFile, error) {
		return &telegram.DownloadedFile{Type: "animation", FileName: title, Data: []byte(body)}, nil
	})
	var challenge *vk.CaptchaError
	if !errors.As(err, &challenge) || (!browser && challenge.SID != "sid-1") || !errors.Is(err, repository.ErrVKUploadPending) ||
		strings.Contains(fmt.Sprintf("%+v %#v", err, challenge), file) || strings.Contains(err.Error(), "secret=") {
		t.Fatalf("structured CAPTCHA missing or logs disclose private fields: %v", err)
	}
	target := DocumentCaptchaTarget{Channel: 12, Group: 9, Post: post.ID, VKPost: 1469, Comment: id, TGPost: 2791, TGMedia: 2917}
	manage := func(action, answer string) (string, error) {
		pool := open()

		return ManageDocumentCaptcha(ctx, repository.NewPostRepository(pool), repository.NewCommentRepository(pool),
			newClient(), NewDocumentJournal(keyPath), target, action, answer)
	}
	if adopt {
		original := &vkid.Token{AccessToken: "private-token", UserID: 42, ClientID: "123"}
		active := &vkid.Token{AccessToken: "new-token", UserID: 42, ClientID: "123"}
		switch outcome {
		case "adopt wrong slot":
			target.Index++
		case "adopt wrong account":
			active.UserID++
		case "adopt wrong application":
			active.ClientID = "999"
		case "adopt sent":
			state, err := journal.read(ctx, repo, 9, id, slot)
			if err != nil {
				t.Fatal(err)
			}
			state.Stage = "sent"
			if err := journal.Writer(repo, 9, id, slot)(ctx, state); err != nil {
				t.Fatal(err)
			}
		case "adopt publication pending":
			if err := repo.BeginCommentPublication(ctx, id); err != nil {
				t.Fatal(err)
			}
		}

		readUploads := func() string {
			t.Helper()
			var snapshot string
			if err := db.QueryRowContext(ctx, `SELECT vk_media_uploads::text FROM comments WHERE id = $1`, id).Scan(&snapshot); err != nil {
				t.Fatal(err)
			}
			return snapshot
		}
		before := readUploads()
		adoptDocument := func() error {
			return AdoptDocumentGIF(ctx, repository.NewCommentRepository(open()), NewDocumentJournal(keyPath),
				target, -9, 18, original, active, func(context.Context, *vkid.Token) error {
					if outcome == "adopt rejected identity" {
						return errors.New("fixture: different authenticated account")
					}
					return nil
				}, newClient().VerifyExistingGIF)
		}

		err := adoptDocument()
		if saves != 1 || uploads != 1 || creates != 0 {
			t.Fatal("adoption repeated upload or published a comment")
		}
		if outcome != "adopt success" {
			if err == nil || readUploads() != before {
				t.Fatal("invalid adoption updated the slot")
			}
			return
		}

		if err != nil {
			t.Fatal(err)
		}
		after := readUploads()
		if !strings.Contains(after, "docs_save:"+slot) || !strings.Contains(after, "docs_adopted:"+slot) ||
			!strings.Contains(after, "doc-9_18") {
			t.Fatal("adoption did not preserve the evidence and attach the document")
		}
		if err := adoptDocument(); err != nil || readUploads() != after {
			t.Fatalf("adoption was not idempotent: %v", err)
		}
		for range 2 {
			if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil {
				t.Fatal(err)
			}
		}
		if saves != 1 || uploads != 1 || creates != 1 {
			t.Fatal("normal migration did not reuse the adopted document exactly once")
		}
		return
	}

	if refresh {
		result, err := manage("status", "")
		if err != nil || result != "stage=captcha refresh_used=false browser_ready=true" || saves != 1 {
			t.Fatalf("unexpected status before refresh: %q, err=%v, saves=%d", result, err, saves)
		}
		_, attemptErr := manage("refresh-challenge", "")
		if saves != 2 || uploads != 1 {
			t.Fatal("refresh did not repeat exactly one saved request")
		}
		if _, err := manage("refresh-challenge", ""); err == nil || saves != 2 {
			t.Fatal("restart allowed another refresh")
		}
		var rearmed bool
		if err := db.QueryRowContext(ctx, `SELECT vk_media_uploads ? 'docs_rearmed:2917:0' FROM comments WHERE id = $1`, id).
			Scan(&rearmed); err != nil || !rearmed {
			t.Fatal("legacy rearm marker was lost")
		}

		switch outcome {
		case "refresh challenge":
			if result, err := manage("status", ""); !errors.Is(attemptErr, vk.ErrCaptchaRequired) || err != nil ||
				result != "stage=captcha refresh_used=true browser_ready=true" {
				t.Fatalf("fresh challenge was not saved: %q, %v", result, err)
			}
			_, err := ManageDocumentCaptcha(ctx, posts, repo, newClient(), journal, target, "resume-web", "",
				func(_ context.Context, challenge vk.DocumentBrowserChallenge) (string, error) {
					if !strings.HasSuffix(challenge.RedirectURI, "=fresh") {
						t.Fatal("browser received obsolete challenge")
					}
					return "fixture-confirmation", nil
				})
			if err != nil || saves != 3 || uploads != 1 {
				t.Fatalf("resume-web after refresh: %v", err)
			}
		case "refresh success":
			if attachment, err := repo.CommentMediaUpload(ctx, id, slot); attemptErr != nil || err != nil || attachment != "doc-9_18" {
				t.Fatalf("verified document was not recorded: %v / %v", attemptErr, err)
			}
		default:
			if result, err := manage("status", ""); attemptErr == nil || err != nil || result != "stage=sent refresh_used=true browser_ready=false" {
				t.Fatalf("unresolved operation was released: %q, %v", result, err)
			}
		}

		return
	}
	if browser {
		link, err := manage("show", "")
		sealed, readErr := repo.ReadDocumentSave(ctx, id, slot)
		reopened := repository.NewCommentRepository(open())
		saved, stateErr := NewDocumentJournal(keyPath).read(ctx, reopened, 9, id, slot)
		if err != nil || readErr != nil || stateErr != nil || link != "https://id.vk.ru/not_robot_captcha?session_token=browser-1" ||
			saved.Subcode != 123 || saved.RemixID != remixID || strings.Contains(sealed, remixID) ||
			strings.Contains(fmt.Sprintf("%+v %#v", saved, challenge), "session_token") {
			t.Fatal("browser challenge missing after restart or exposed outside the protected state")
		}
		if _, err := manage("resume", "unsupported-answer"); err == nil || saves != 1 || uploads != 1 {
			t.Fatal("classic resume accepted a browser challenge")
		}

		complete := func(complete CompleteBrowserCaptcha) error {
			pool := open()
			_, err := ManageDocumentCaptcha(ctx, repository.NewPostRepository(pool), repository.NewCommentRepository(pool),
				newClient(), NewDocumentJournal(keyPath), target, "resume-web", "", complete)

			return err
		}
		cancelled := errors.New("fixture closed")
		if err := complete(func(context.Context, vk.DocumentBrowserChallenge) (string, error) {
			return "", cancelled
		}); !errors.Is(err, cancelled) || saves != 1 {
			t.Fatal("closed widget crossed the docs.save boundary")
		}

		proof := func(_ context.Context, challenge vk.DocumentBrowserChallenge) (string, error) {
			if challenge.RemixID != remixID || challenge.RedirectURI != link {
				t.Fatal("wrong challenge passed to browser")
			}

			return "fixture-confirmation", nil
		}
		if outcome == "browser expired" {
			saved.ChallengeUntil = time.Now().Add(-time.Second)
			if err := journal.Writer(repo, 9, id, slot)(ctx, saved); err != nil {
				t.Fatal(err)
			}
			if err := complete(proof); err == nil || saves != 1 {
				t.Fatal("expired challenge crossed the docs.save boundary")
			}

			return
		}

		result := complete(proof)
		if saves != 2 || uploads != 1 || strings.Contains(fmt.Sprint(result), "fixture-confirmation") {
			t.Fatal("browser resume replayed upload or exposed proof")
		}
		switch outcome {
		case "browser repeat":
			replacement, err := manage("show", "")
			if !errors.Is(result, vk.ErrCaptchaRequired) || err != nil || !strings.HasSuffix(replacement, "browser-2") {
				t.Fatal("replacement challenge was not stored")
			}
		case "browser lost":
			if result == nil || complete(proof) == nil || saves != 2 {
				t.Fatal("unknown save outcome was replayed")
			}
		default:
			if result != nil {
				t.Fatal(result)
			}
			for range 2 {
				if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil {
					t.Fatal(err)
				}
			}
			if creates != 1 || saves != 2 || uploads != 1 {
				t.Fatal("resumed document or comment was duplicated")
			}
		}

		return
	}

	if outcome == "success" {
		checkDocumentCaptchaPair(t, svc, open(), 0, 0)
	}

	if _, err := manage("rearm-legacy", ""); err == nil {
		t.Fatal("tracked reservation was cleared")
	}
	if err := svc.migrateComments(ctx, post, 1469, false, false); !errors.Is(err, repository.ErrVKUploadPending) || saves != 1 {
		t.Fatalf("worker retried held upload: %v", err)
	}
	if _, err := manage("resume", "wrong"); !errors.Is(err, vk.ErrCaptchaRequired) {
		t.Fatalf("wrong answer did not produce persisted challenge: %v", err)
	}
	if image, err := manage("show", ""); err != nil || !strings.HasSuffix(image, "secret=2") {
		t.Fatalf("replacement CAPTCHA unavailable: %v", err)
	}
	if outcome == "db failure" {
		_, err := db.ExecContext(ctx, `CREATE FUNCTION refuse_final_receipt() RETURNS trigger AS $body$
		BEGIN
		    IF NEW.vk_media_uploads->>'2917:0' = 'doc-9_18' THEN RAISE EXCEPTION 'fixture receipt write failed'; END IF;
		    RETURN NEW;
		END $body$ LANGUAGE plpgsql;
		CREATE TRIGGER refuse_final_receipt BEFORE UPDATE ON comments
		    FOR EACH ROW EXECUTE FUNCTION refuse_final_receipt()`)
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err = manage("resume", "right")
	if outcome != "success" && err == nil {
		t.Fatal("unconfirmed save completed")
	}
	if outcome == "expired" || outcome == "lost" {
		if _, err := manage("resume", "right"); err == nil || saves != 3 || uploads != 1 {
			t.Fatalf("unresolved request replayed: %v", err)
		}
		return
	}
	if verificationCaptcha {
		reopened := repository.NewCommentRepository(open())
		saved, err := NewDocumentJournal(keyPath).read(ctx, reopened, 9, id, slot)
		if err != nil || saved.Stage != "receipt" || saved.ID != 18 || saved.Owner != owner ||
			saved.SID != "" || saved.Image != "" || saves != 3 || verificationCalls != 1 {
			t.Fatalf("verification CAPTCHA changed the saved receipt: stage=%q, owner=%d, id=%d, saves=%d, verification=%d, err=%v",
				saved.Stage, saved.Owner, saved.ID, saves, verificationCalls, err)
		}

		verificationCaptcha = false
		if _, err := manage("resume", "unused-answer"); err != nil || verificationCalls != 2 || saves != 3 {
			t.Fatalf("resume did not only verify the saved document: saves=%d, verification=%d, err=%v", saves, verificationCalls, err)
		}
	} else if outcome == "verify unavailable" || outcome == "db failure" {
		available = true
		if outcome == "db failure" {
			if _, err := db.ExecContext(ctx, "DROP TRIGGER refuse_final_receipt ON comments"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := manage("resume", ""); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if outcome == "success" {
		checkDocumentCaptchaPair(t, svc, open(), 1, 1)
	}
	if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil || uploads != 1 || saves != 3 || creates != 1 {
		t.Fatalf("replayed migration: uploads=%d saves=%d comments=%d err=%v", uploads, saves, creates, err)
	}
}

type captchaPairSource struct {
	MockTGClient
	history, threads int
	stop             error
}

func (s *captchaPairSource) GetChannelHistory(context.Context, int64, int) ([]telegram.Message, error) {
	s.history++
	return nil, s.stop
}

func (s *captchaPairSource) GetCommentThreads(context.Context, int64, []int) (map[int]telegram.CommentThread, error) {
	s.threads++
	return nil, s.stop
}

func checkDocumentCaptchaPair(t *testing.T, svc *MigrationService, pool *sql.DB, wantHistory, wantThreads int) {
	t.Helper()
	probe := &captchaPairSource{stop: errors.New("stop at Telegram boundary")}
	restarted := &MigrationService{tgClient: probe, postRepo: repository.NewPostRepository(pool), cfg: svc.cfg, log: svc.log}
	pair := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 9}
	other := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 10}

	migration := restarted.MigrateChannel(t.Context(), pair)
	sync := restarted.SyncComments(t.Context(), pair)

	if probe.history != wantHistory || probe.threads != wantThreads ||
		(wantHistory == 0 && (migration != nil || sync != nil)) ||
		(wantHistory > 0 && (!errors.Is(migration, probe.stop) || !errors.Is(sync, probe.stop))) {
		t.Fatalf("unexpected pair processing: history=%d, threads=%d, errors=%v / %v", probe.history, probe.threads, migration, sync)
	}

	if err := restarted.MigrateChannel(t.Context(), other); !errors.Is(err, probe.stop) || probe.history != wantHistory+1 {
		t.Fatal("independent VK group was blocked")
	}
}
