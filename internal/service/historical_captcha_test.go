package service

import (
	"context"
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
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestHistoricalCaptchaRecovery(t *testing.T) {
	for _, outcome := range []string{
		"post", "comment", "image", "lost", "already", "repeat", "expired", "unsupported", "text", "attachment", "reply",
		"plan", "pair", "closed", "token", "dry-run", "disabled", "operation", "widget", "normal", "denied", "missing key", "commit",
	} {
		t.Run(outcome, func(t *testing.T) { testHistoricalCaptcha(t, outcome) })
	}
}

func testHistoricalCaptcha(t *testing.T, outcome string) {
	t.Helper()
	ctx := t.Context()
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	const original = "https://t.me/fixture_public_art"
	const desired = "@fixture_public_art"
	const remix = "18446744073709551615"
	pair := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	other := domain.ChannelMapping{TelegramChannelID: 456, VKGroupID: 10}
	cfg := &config.Config{ChannelMappings: map[int64]int64{123: 9, 456: 10}, VKRepairHistoricalLinks: true}
	posts := repository.NewPostRepository(db)
	comments := repository.NewCommentRepository(db)
	post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 1, Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	method, id := "wall.editComment", int64(202)
	if outcome == "post" {
		post.Text, method, id = original, "wall.edit", 0
	}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 201); err != nil {
		t.Fatal(err)
	}
	if id != 0 {
		if err := comments.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 2, Text: original,
			Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}); err != nil {
			t.Fatal(err)
		}
		rows, err := comments.GetAllByPostID(ctx, post.ID)
		if err != nil || len(rows) != 1 {
			t.Fatal("missing fixture comment")
		}
		if err := comments.MarkCompleted(ctx, rows[0].ID, id, nil, []int64{id}); err != nil {
			t.Fatal(err)
		}
	}
	second := &domain.Post{TelegramChannelID: 456, VKGroupID: 10, TelegramMessageID: 3, Text: original,
		Status: domain.StatusCompleted, CreatedAt: time.Unix(3, 0)}
	if err := posts.CreateWithMedia(ctx, second, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, second.ID, 301); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, historicalJournalName)
	key := filepath.Join(dir, "key")
	if outcome != "missing key" {
		if err := os.WriteFile(key, make([]byte, 32), 0600); err != nil {
			t.Fatal(err)
		}
	}
	text, photo, parent := original, 5, 12
	edits, reads := 0, 0
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/wall.getComment", "/method/wall.getById":
			reads++
			if r.FormValue("success_token") != "" || r.FormValue("remixstlid") != "" {
				t.Fatal("confirmation leaked to read request")
			}
			record := int64(201)
			if id != 0 {
				record = id
			}
			fmt.Fprintf(w, `{"response":{"items":[{"id":%d,"owner_id":-9,"post_id":201,"text":%q,"reply_to_comment":%d,
				"parents_stack":[12],"attachments":[{"type":"photo","photo":{"owner_id":-9,"id":%d,"access_key":"privateKey"}}]}]}}`, record, text, parent, photo)
		case "/method/" + method:
			edits++
			if _, err := os.Stat(path); err != nil || r.FormValue("owner_id") != "-9" || r.FormValue("message") != desired ||
				r.FormValue("attachments") != "photo-9_5_privateKey" || id > 0 && r.FormValue("comment_id") != "202" ||
				id == 0 && r.FormValue("post_id") != "201" {
				t.Fatal("unsafe VK edit")
			}
			if edits == 1 || outcome == "expired" && edits == 2 {
				if r.FormValue("success_token") != "" || r.FormValue("remixstlid") != "" {
					t.Fatal("stale confirmation")
				}
			} else if outcome == "image" {
				if r.FormValue("captcha_key") != "privateProof" || r.FormValue("captcha_sid") != "privateSID" || r.FormValue("success_token") != "" {
					t.Fatal("incorrect classic CAPTCHA response")
				}
			} else if r.FormValue("success_token") != "privateProof" || r.FormValue("remixstlid") != remix {
				t.Fatal("missing browser confirmation")
			}
			if outcome == "normal" {
				text = desired
				fmt.Fprint(w, `{"response":1}`)
				return
			}
			if outcome == "denied" {
				fmt.Fprint(w, `{"error":{"error_code":15,"error_msg":"private"}}`)
				return
			}
			if outcome == "image" && edits == 1 {
				fmt.Fprint(w, `{"error":{"error_code":14,"captcha_sid":"privateSID","captcha_img":"https://vk.com/captcha.php?secret=private"}}`)
				return
			}
			if outcome == "unsupported" {
				fmt.Fprint(w, `{"error":{"error_code":14,"captcha_sid":"privateSID"}}`)
				return
			}
			if edits == 1 || edits == 2 && (outcome == "repeat" || outcome == "expired") {
				fmt.Fprintf(w, `{"error":{"error_code":14,"captcha_sid":"privateSID","redirect_uri":"https://id.vk.ru/not_robot_captcha?session_token=private%d","remixstlid":%s}}`, edits, remix)
				return
			}
			text = desired
			if outcome == "lost" {
				fmt.Fprint(w, `{"response":`)
			} else if id == 0 {
				fmt.Fprint(w, `{"response":{"post_id":201}}`)
			} else {
				fmt.Fprint(w, `{"response":1}`)
			}
		default:
			t.Fatal("unexpected VK method")
		}
	})
	log := &historicalLinkLog{}
	newService := func(token string) *MigrationService {
		pool := open()
		limiter := ratelimiter.New(100)
		t.Cleanup(limiter.Stop)
		s := &MigrationService{tgClient: &MockTGClient{}, vkClient: vk.NewClient(vk.StaticToken(token), limiter, log), cfg: cfg, log: log,
			postRepo: repository.NewPostRepository(pool), commentRepo: repository.NewCommentRepository(pool), documentJournal: NewDocumentJournal(key)}
		s.historicalLinks.setIdle(123, true)
		s.historicalLinks.setIdle(456, true)
		return s
	}
	s := newService("privateToken")

	err := s.repairHistoricalLinks(ctx, pair)

	data, readErr := os.ReadFile(path)
	if outcome == "normal" || outcome == "denied" || outcome == "missing key" {
		if !errors.Is(readErr, os.ErrNotExist) || (err == nil) != (outcome == "normal") || (edits == 0) != (outcome == "missing key") {
			t.Fatalf("unexpected worker result: %v, edits=%d", err, edits)
		}
		return
	}
	if !errors.Is(err, vk.ErrCaptchaRequired) || readErr != nil || !strings.Contains(log.line, "vk_method "+method) ||
		strings.Contains(string(data)+log.line+fmt.Sprint(err), "private") || strings.Contains(string(data), original) {
		t.Fatalf("missing or unsafe checkpoint: %v %v %s", err, readErr, log.line)
	}
	if _, err := db.ExecContext(ctx, "UPDATE historical_link_repairs SET next_attempt_at = NOW()"); err != nil {
		t.Fatal(err)
	}
	s = newService("privateToken")
	previousReads := reads
	for _, mapping := range []domain.ChannelMapping{pair, other} {
		if err := s.repairHistoricalLinks(ctx, mapping); err != nil || reads != previousReads || edits != 1 {
			t.Fatal("blocked worker contacted VK after restart")
		}
	}
	operation := ""
	manage := func(action string) (string, error) {
		return ManageHistoricalCaptcha(ctx, cfg, s.postRepo, s.commentRepo.(*repository.CommentRepository), s.vkClient.(*vk.Client),
			s.documentJournal, action, operation, func(_ context.Context, challenge vk.DocumentBrowserChallenge) (string, error) {
				if outcome == "image" {
					if !strings.HasPrefix(challenge.Image, "https://vk.com/captcha.php") {
						t.Fatal("missing CAPTCHA image")
					}
					return "privateProof", nil
				}
				if challenge.Method != method || challenge.RemixID != remix || !strings.Contains(challenge.RedirectURI, "session_token=private") {
					t.Fatal("incorrect browser challenge")
				}
				if outcome == "widget" {
					return "", vk.ErrWallCaptchaUnsupported
				}
				if outcome == "closed" {
					return "", errors.New("private")
				}
				return "privateProof", nil
			})
	}
	status, err := manage("status")
	if err != nil || !strings.Contains(status, "method="+method) || strings.Contains(status, "private") {
		t.Fatalf("unexpected status: %s %v", status, err)
	}
	operation = strings.TrimPrefix(strings.Fields(status)[0], "operation=")
	if _, err := manage("retry"); err == nil || edits != 1 {
		t.Fatal("retry accepted a live or unsupported CAPTCHA")
	}
	if _, err := manage("check"); err == nil || edits != 1 {
		t.Fatal("check edited an unchanged record")
	}
	switch outcome {
	case "text":
		text = "user changes"
	case "attachment":
		photo++
	case "reply":
		parent++
	case "already":
		text = desired
	case "plan":
		if _, err := db.ExecContext(ctx, "UPDATE historical_link_repairs SET plan = '{}'"); err != nil {
			t.Fatal(err)
		}
	case "pair":
		cfg.ChannelMappings[123] = 10
	case "dry-run":
		cfg.VKRepairHistoricalLinksDryRun = true
	case "disabled":
		cfg.VKRepairHistoricalLinks = false
	case "operation":
		operation = "another"
	case "token":
		s = newService("differentToken")
	case "expired":
		j, err := s.documentJournal.lockHistorical()
		if err != nil {
			t.Fatal(err)
		}
		entry, err := j.read()
		if err != nil {
			t.Fatal(err)
		}
		entry.Edit.Challenge.Until = time.Now().Add(-time.Minute)
		if err := j.save(*entry); err != nil {
			t.Fatal(err)
		}
		j.dir.Close()
		if _, err := manage("resume-web"); err == nil || edits != 1 {
			t.Fatal("expired challenge used")
		}
		if _, err := manage("retry"); err == nil || edits != 2 {
			t.Fatal("expired challenge was not renewed")
		}
	}

	_, err = manage("resume-web")

	want := 2
	switch outcome {
	case "already":
		want = 1
	case "expired":
		want = 3
	case "lost", "repeat":
		if err == nil || edits != 2 {
			t.Fatal("unconfirmed result accepted")
		}
		if outcome == "lost" {
			_, err = manage("check")
		} else {
			want = 3
			_, err = manage("resume-web")
		}
	case "widget":
		status, statusErr := manage("status")
		if err == nil || statusErr != nil || !strings.Contains(status, "stage=unsupported") || edits != 1 {
			t.Fatal("unsupported widget accepted")
		}
		return
	case "text", "attachment", "reply", "plan", "pair", "token", "closed", "unsupported", "dry-run", "disabled", "operation":
		if err == nil || edits != 1 || strings.Contains(err.Error(), "private") {
			t.Fatal("unsafe recovery or leaked secret")
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("lost blocked state")
		}
		return
	}
	var state string
	if err != nil || edits != want || text != desired || db.QueryRowContext(ctx, "SELECT state FROM historical_link_repairs").Scan(&state) != nil || state != "done" {
		t.Fatalf("recovery: edits=%d state=%s err=%v", edits, state, err)
	}
	if outcome == "commit" {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := manage("check"); err != nil || edits != want {
			t.Fatal("commit reconciliation repeated edit")
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("completed edit still blocked")
	}
}

func TestHistoricalCaptchaJournalGuards(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	key := NewDocumentJournal(path)
	j, err := key.lockHistorical()
	if err != nil {
		t.Fatal(err)
	}
	defer j.dir.Close()
	entry := historicalEdit{Operation: "fixture", Edit: vk.WallEditState{TokenHash: "fixtureSecretHash", SID: "fixtureSecretSID"}}

	_, busy := NewDocumentJournal(path).lockHistorical()
	missing := j.save(entry)

	if !errors.Is(busy, errHistoricalBusy) || !errors.Is(missing, errHistoricalJournal) {
		t.Fatal("unlocked or unencrypted journal")
	}
	if err := os.WriteFile(path, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := j.save(entry); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(j.path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("journal must be private")
	}
	data, err := os.ReadFile(j.path)
	if err != nil || strings.Contains(string(data)+fmt.Sprintf("%v %#v", entry, entry.Edit), "fixtureSecret") {
		t.Fatal("unprotected edit")
	}
	data[len(data)-1] ^= 1
	if err := os.WriteFile(j.path, data, 0600); err != nil {
		t.Fatal(err)
	}

	got, err := j.read()

	if got != nil || !errors.Is(err, errHistoricalJournal) {
		t.Fatal("modified journal accepted")
	}
}
