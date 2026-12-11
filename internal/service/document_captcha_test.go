package service

import (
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
)

func TestDocumentCaptchaPersistsAndResumesWithoutMultipart(t *testing.T) {
	for _, outcome := range []string{"success", "expired", "lost", "verify unavailable", "db failure", "verify users.get CAPTCHA", "verify docs.getById CAPTCHA", "legacy"} {
		t.Run(outcome, func(t *testing.T) {
			testDocumentCaptcha(t, outcome)
		})
	}
}

func testDocumentCaptcha(t *testing.T, outcome string) {
	t.Helper()
	const slot = "2917:0"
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
	if outcome == "legacy" {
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

		return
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
			fmt.Fprintf(w, `{"response":[{"owner_id":%d,"id":18,"title":%q,"size":%d,"url":"https://photo.userapi.com/doc"}]}`, owner, title, len(body))
		case "/doc":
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
	if !errors.As(err, &challenge) || challenge.SID != "sid-1" || !errors.Is(err, repository.ErrVKUploadPending) ||
		strings.Contains(fmt.Sprintf("%+v %#v", err, challenge), file) || strings.Contains(err.Error(), "secret=") {
		t.Fatalf("structured CAPTCHA missing or logs disclose private fields: %v", err)
	}
	target := DocumentCaptchaTarget{Channel: 12, Group: 9, Post: post.ID, VKPost: 1469, Comment: id, TGPost: 2791, TGMedia: 2917}
	manage := func(action, answer string) (string, error) {
		pool := open()

		return ManageDocumentCaptcha(ctx, repository.NewPostRepository(pool), repository.NewCommentRepository(pool),
			newClient(), NewDocumentJournal(keyPath), target, action, answer)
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
	if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.migrateComments(ctx, post, 1469, false, false); err != nil || uploads != 1 || saves != 3 || creates != 1 {
		t.Fatalf("replayed migration: uploads=%d saves=%d comments=%d err=%v", uploads, saves, creates, err)
	}
}
