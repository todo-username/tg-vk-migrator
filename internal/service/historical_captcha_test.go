package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

func TestHistoricalCaptchaRecovery(t *testing.T) {
	for _, outcome := range []string{
		"post", "comment", "image", "lost", "already", "repeat", "expired", "unsupported", "text", "attachment", "reply",
		"plan", "pair", "closed", "token", "dry-run", "disabled", "operation", "widget", "normal", "denied", "missing key", "commit",
		"renew", "retry cannot edit", "renew editability missing", "rotated applied", "other account", "other app", "wrong owner", "legacy", "hold lost",
	} {
		t.Run(outcome, func(t *testing.T) { testHistoricalCaptcha(t, outcome) })
	}
}

func TestHistoricalCommentBatch(t *testing.T) {
	for _, outcome := range []string{"deferred", "auth", "flood", "uncertain", "captcha"} {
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
	batch := outcome == "deferred" || outcome == "auth" || outcome == "flood" || outcome == "uncertain" || outcome == "captcha"
	method, id := "wall.editComment", int64(202)
	if batch {
		id = 203
	}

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
	if batch {
		if err := comments.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 4, Text: original,
			Status: domain.StatusPending, CreatedAt: time.Unix(4, 0)}); err != nil {
			t.Fatal(err)
		}
		rows, err := comments.GetAllByPostID(ctx, post.ID)
		if err != nil || len(rows) != 2 || rows[1].TelegramMessageID != 4 {
			t.Fatal("missing second comment")
		}
		if err := comments.MarkCompleted(ctx, rows[1].ID, 202, nil, []int64{202}); err != nil {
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
		case "/method/users.get":
			owner := 42
			if outcome == "wrong owner" {
				owner++
			}
			fmt.Fprintf(w, `{"response":[{"id":%d}]}`, owner)
		case "/method/wall.getComment", "/method/wall.getById":
			reads++
			if r.FormValue("success_token") != "" || r.FormValue("remixstlid") != "" || r.FormValue("captcha_sid") != "" || r.FormValue("captcha_key") != "" {
				t.Fatal("confirmation leaked to read request")
			}
			record := int64(201)
			if id != 0 {
				record = id
				if r.FormValue("comment_id") == "202" && batch {
					if outcome != "deferred" {
						t.Fatal("batch continued after failed edit")
					}
					record = 202
				}
			}
			editability := fmt.Sprintf(`"can_edit":%t,`, outcome != "deferred" || record == 202)
			if edits > 0 {
				switch outcome {
				case "retry cannot edit":
					editability = `"can_edit":false,`
				case "renew editability missing":
					editability = ""
				}
			}

			fmt.Fprintf(w, `{"response":{"items":[{%s"id":%d,"owner_id":-9,"post_id":201,"text":%q,"reply_to_comment":%d,
				"parents_stack":[12],"attachments":[{"type":"photo","photo":{"owner_id":-9,"id":%d,"access_key":"privateKey"}}]}]}}`, editability, record, text, parent, photo)
		case "/method/" + method:
			edits++
			wantComment := strconv.FormatInt(id, 10)
			if outcome == "deferred" {
				wantComment = "202"
			}
			if _, err := os.Stat(path); err != nil || r.FormValue("owner_id") != "-9" || r.FormValue("message") != desired ||
				r.FormValue("attachments") != "photo-9_5_privateKey" || id > 0 && r.FormValue("comment_id") != wantComment ||
				id == 0 && r.FormValue("post_id") != "201" {
				t.Fatal("unsafe VK edit")
			}
			if edits == 1 || outcome == "flood" || (outcome == "expired" || outcome == "renew") && edits == 2 {
				if r.FormValue("success_token") != "" || r.FormValue("remixstlid") != "" || r.FormValue("captcha_sid") != "" || r.FormValue("captcha_key") != "" {
					t.Fatal("stale confirmation")
				}
			} else if outcome == "image" {
				if r.FormValue("captcha_key") != "privateProof" || r.FormValue("captcha_sid") != "privateSID" || r.FormValue("success_token") != "" {
					t.Fatal("incorrect classic CAPTCHA response")
				}
			} else if r.FormValue("success_token") != "privateProof" || r.FormValue("remixstlid") != remix {
				t.Fatal("missing browser confirmation")
			}
			switch outcome {
			case "auth":
				fmt.Fprint(w, `{"error":{"error_code":5}}`)
				return
			case "flood":
				fmt.Fprint(w, `{"error":{"error_code":9}}`)
				return
			case "uncertain":
				fmt.Fprint(w, `{"response":`)
				return
			case "normal", "deferred":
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
			if edits == 1 || edits == 2 && (outcome == "repeat" || outcome == "expired" || outcome == "renew") {
				fmt.Fprintf(w, `{"error":{"error_code":14,"captcha_sid":"privateSID","redirect_uri":"https://id.vk.ru/not_robot_captcha?session_token=private%d","remixstlid":%s}}`, edits, remix)
				return
			}
			text = desired
			if outcome == "lost" || outcome == "hold lost" {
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
		var provider vk.TokenProvider = vk.StaticToken(token)
		switch outcome {
		case "renew", "renew editability missing", "rotated applied", "other account", "other app", "wrong owner", "legacy":
			if outcome == "legacy" && token == "privateToken" {
				break
			}
			saved := &vkid.Token{ClientID: "app", DeviceID: "device", UserID: 42, AccessToken: token,
				RefreshToken: "fixture", ExpiresAt: time.Now().Add(time.Hour)}
			if token != "privateToken" && outcome == "other account" {
				saved.UserID++
			}
			if token != "privateToken" && outcome == "other app" {
				saved.ClientID = "another"
			}
			file := filepath.Join(t.TempDir(), "fixture.json")
			if err := vkid.SaveToken(file, saved); err != nil {
				t.Fatal(err)
			}
			source, err := vkid.NewTokenSource(file)
			if err != nil {
				t.Fatal(err)
			}
			provider = source
		}
		s := &MigrationService{tgClient: &MockTGClient{}, vkClient: vk.NewClient(provider, limiter, log), cfg: cfg, log: log,
			postRepo: repository.NewPostRepository(pool), commentRepo: repository.NewCommentRepository(pool), documentJournal: NewDocumentJournal(key)}
		s.historicalLinks.setIdle(123, true)
		s.historicalLinks.setIdle(456, true)
		return s
	}
	s := newService("privateToken")

	err := s.repairHistoricalLinks(ctx, pair)

	data, readErr := os.ReadFile(path)
	if batch {
		var waiting, done, total int
		queryErr := db.QueryRowContext(ctx, `
			SELECT count(*) FILTER (WHERE vk_comment_id=203 AND state='waiting' AND plan IS NOT NULL AND next_attempt_at>NOW()),
			       count(*) FILTER (WHERE vk_comment_id=202 AND state='done' AND plan IS NULL), count(*)
			FROM historical_link_repairs WHERE vk_comment_id IN (202,203)`).Scan(&waiting, &done, &total)
		if queryErr != nil || waiting != 1 || edits == 0 || outcome != "flood" && edits != 1 {
			t.Fatalf("unexpected batch state: %v waiting=%d edits=%d", queryErr, waiting, edits)
		}
		if outcome == "deferred" {
			if err != nil || done != 1 || total != 2 || !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("batch did not complete second edit: %v done=%d total=%d journal=%v", err, done, total, readErr)
			}
			return
		}
		if err == nil || total != 1 {
			t.Fatalf("batch continued: %v total=%d", err, total)
		}
		if outcome == "auth" || outcome == "flood" {
			want := api.ErrAuth
			if outcome == "flood" {
				want = api.ErrFlood
			}
			if !errors.Is(err, want) || !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("unexpected rejection: %v journal=%v", err, readErr)
			}
			return
		}
		if readErr != nil || errors.Is(err, vk.ErrCaptchaRequired) != (outcome == "captcha") {
			t.Fatalf("missing checkpoint: %v journal=%v", err, readErr)
		}
		before := reads
		if err := newService("privateToken").repairHistoricalLinks(ctx, pair); err != nil || reads != before || edits != 1 {
			t.Fatal("blocked batch resumed after restart")
		}
		return
	}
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
	admin := func(action, reason string, confirmed bool) (string, error) {
		cmd := HistoricalCaptchaCommand{Action: action, Operation: operation, Reason: reason, Confirm: confirmed, PlatformClear: confirmed}
		return ManageHistoricalCaptcha(ctx, cfg, s.postRepo, s.commentRepo.(*repository.CommentRepository), nil,
			s.documentJournal, cmd, nil)
	}
	manage := func(action string) (string, error) {
		return ManageHistoricalCaptcha(ctx, cfg, s.postRepo, s.commentRepo.(*repository.CommentRepository), s.vkClient.(*vk.Client),
			s.documentJournal, HistoricalCaptchaCommand{Action: action, Operation: operation, Confirm: action == "renew", PlatformClear: action == "renew"}, func(_ context.Context, challenge vk.DocumentBrowserChallenge) (string, error) {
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
	case "other account", "other app", "wrong owner", "legacy", "rotated applied":
		s = newService("refreshed")
		text = desired
		before := reads

		_, err := manage("check")

		if outcome == "rotated applied" {
			if err != nil || edits != 1 || reads != before+1 {
				t.Fatal("refreshed credential failed to reconcile an applied edit")
			}
		} else if err == nil || reads != before || edits != 1 {
			t.Fatal("unverified account read or edited the publication")
		}
		return
	case "expired", "renew", "retry cannot edit", "renew editability missing":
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
		action := "retry"
		if outcome == "renew" || outcome == "renew editability missing" {
			s = newService("refreshed")
			if _, err := manage("retry"); err == nil || edits != 1 {
				t.Fatal("ordinary retry accepted a rotated credential")
			}
			if _, err := manage("check"); err == nil || !strings.Contains(err.Error(), "not applied") || edits != 1 {
				t.Fatal("refreshed read-only check was unsafe")
			}
			action = "renew"
		}
		if outcome == "retry cannot edit" || outcome == "renew editability missing" {
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			_, err = manage(action)

			if err == nil || err.Error() != "VK did not confirm that the comment can be edited; no edit was sent; historical edit remains blocked" || edits != 1 {
				t.Fatal("недопустимая попытка редактирования или небезопасная диагностика")
			}
			if _, err := manage("check"); err == nil || !strings.Contains(err.Error(), "not applied") || edits != 1 {
				t.Fatal("проверка результата недоступна или выполнила редактирование")
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatal("журнал изменился после отказа в редактировании")
			}

			return
		}

		if _, err := manage(action); err == nil || edits != 2 {
			t.Fatal("expired challenge was not renewed")
		}
	}

	_, err = manage("resume-web")

	switch outcome {
	case "text", "attachment", "reply", "unsupported", "token", "hold lost":
		if err == nil || strings.Contains(err.Error(), "private") || (outcome != "hold lost" && edits != 1) || (outcome == "hold lost" && edits != 2) {
			t.Fatal("unsafe recovery or leaked secret")
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("lost blocked state")
		}
		reason := map[string]string{"attachment": "attachments", "token": "authorization", "hold lost": "uncertain"}[outcome]
		if reason == "" {
			reason = outcome
		}
		before := edits
		if _, err := admin("quarantine", reason, false); err == nil {
			t.Fatal("missing confirmation accepted")
		}

		_, err = admin("quarantine", reason, true)

		if err != nil || edits != before {
			t.Fatalf("quarantine: %v", err)
		}
		if _, err := admin("release", "", false); err == nil {
			t.Fatal("released without platform clearance")
		}
		if _, err := manage("resume-web"); err == nil || edits != before {
			t.Fatal("edited while on hold")
		}
		if outcome == "hold lost" {
			if _, err := manage("check"); err != nil || edits != before {
				t.Fatal("read-only reconciliation failed on hold")
			}
		}
		if _, err := admin("release", "", true); err != nil {
			t.Fatal(err)
		}
		status, err := manage("status")
		if err != nil || !strings.Contains(status, "stage=archived") || !strings.Contains(status, "reason="+reason) || strings.Contains(status, "private") {
			t.Fatalf("archive status: %v %s", err, status)
		}
		var preserved bool
		if err := db.QueryRowContext(ctx, "SELECT state = 'quarantined' AND plan IS NOT NULL FROM historical_link_repairs").Scan(&preserved); err != nil || !preserved {
			t.Fatal("quarantine lost the original plan or marked it done")
		}
		if candidate, err := posts.NextHistoricalLinkCandidate(ctx, pair, false); err != nil || candidate != nil {
			t.Fatal("quarantined record selected for automatic repair")
		}
		if err := posts.StartHistoricalLinkSweep(ctx, other); err != nil {
			t.Fatal(err)
		}
		if candidate, err := posts.NextHistoricalLinkCandidate(ctx, other, false); err != nil || candidate == nil {
			t.Fatal("other pair not released")
		}
		if _, err := admin("restore", "", true); err != nil {
			t.Fatal(err)
		}
		if outcome == "token" {
			s = newService("privateToken")
		}
		text, photo, parent = desired, 5, 12
		if _, err := manage("check"); err != nil || edits != before {
			t.Fatalf("restore replayed edit: %v", err)
		}
		return
	}
	want := 2
	switch outcome {
	case "already":
		want = 1
	case "expired", "renew":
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
	case "plan", "pair", "closed", "dry-run", "disabled", "operation":
		if outcome == "plan" {
			if _, adminErr := admin("quarantine", "text", true); adminErr == nil {
				t.Fatal("quarantine accepted a replaced plan")
			}
			current, readErr := os.ReadFile(path)
			if readErr != nil || string(data) != string(current) {
				t.Fatal("unverified quarantine modified the journal")
			}
		}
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

func TestHistoricalCaptchaRecoverySafeApplyError(t *testing.T) {
	const prefix = "historical VK recovery failed at "
	const suffix = "; check status before continuing"
	const secret = "error_msg=private-message access_token=private-token request_params=private-params"
	for _, tc := range []struct {
		name, action, stage string
		cause               error
		want                string
	}{
		{"wrapped code", "renew", "vk_apply", fmt.Errorf("%s: %w", secret, api.ErrAccess), "vk_apply (VK API 15: access denied)"},
		{"unknown code", "renew", "vk_apply", fmt.Errorf("%s: %w", secret, api.ErrorType(9876)), "vk_apply (VK API 9876: request failed)"},
		{"typed CAPTCHA", "renew", "vk_apply", fmt.Errorf("%s: %w", secret, &vk.CaptchaError{
			SID: "private-sid", Image: "private-image", RedirectURI: "https://example.test/private-redirect",
		}), "vk_apply (VK API 14: manual CAPTCHA required)"},
		{"no code", "renew", "vk_apply", errors.New(secret), "vk_apply"},
		{"zero code", "renew", "vk_apply", fmt.Errorf("%s: %w", secret, api.ErrNoType), "vk_apply"},
		{"retry wrapped code", "retry", "vk_apply", fmt.Errorf("%s: %w", secret, api.ErrAccess), "vk_apply (VK API 15: access denied)"},
		{"different action", "resume-web", "vk_apply", fmt.Errorf("%s: %w", secret, api.ErrAccess), "vk_apply"},
		{"different stage", "renew", "vk_target", fmt.Errorf("%s: %w", secret, api.ErrAccess), "vk_target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := prefix + tc.want + suffix

			got := historicalCaptchaRecoveryError(tc.action, tc.stage, tc.cause)

			if got.Error() != want || errors.Unwrap(got) != nil {
				t.Fatal("диагностика отличается от безопасного сообщения или оборачивает исходную ошибку")
			}
		})
	}
}
