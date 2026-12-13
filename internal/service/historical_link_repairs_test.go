package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type historicalLinkFixtureVK struct {
	MockVKClient
	text           map[[3]int64]string
	reads          int
	edits          int
	unavailable    bool
	blockedComment int64
	blockedChecks  int
	loseReply      bool
}

func (v *historicalLinkFixtureVK) ReadPublishedLinkText(_ context.Context, groupID, postID, commentID int64) (string, error) {
	v.reads++
	text, ok := v.text[[3]int64{groupID, postID, commentID}]
	if !ok {
		return "", errors.New("unknown fixture publication")
	}

	return text, nil
}

func (v *historicalLinkFixtureVK) CheckWallPost(_ context.Context, groupID, postID int64) error {
	if v.unavailable || groupID != 9 || postID != 201 {
		return errors.New("VK target unavailable")
	}

	return nil
}

func (v *historicalLinkFixtureVK) RepairPublishedText(_ context.Context, groupID, postID, commentID int64, previous, desired, expectedState string, _ bool, apply bool) (string, bool, error) {
	id := [3]int64{groupID, postID, commentID}
	current, ok := v.text[id]
	state := fmt.Sprintf("%v/state", id)
	if !ok || (apply && expectedState != state) || (current != previous && current != desired) {
		return "", false, errors.New("fixture state mismatch")
	}

	if current == desired {
		return state, false, nil
	}

	if apply && commentID > 0 && commentID == v.blockedComment {
		v.blockedChecks++

		return "", false, vk.ErrHistoricalCommentEditUnavailable
	}

	if apply {
		v.edits++
		v.text[id] = desired
		if v.loseReply {
			v.loseReply = false

			return "", false, errors.New("VK response lost")
		}
	}

	return state, true, nil
}

func TestHistoricalLinkRepairResumesAfterLostResponse(t *testing.T) {
	openDB := openIsolatedAuditDB(t)
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	other := domain.ChannelMapping{TelegramChannelID: 456, VKGroupID: 10}
	const tgURL = "https://t.me/fixture_channel1/601?single"
	const vkURL = "https://vk.ru/wall-9_201"
	const label = "Ответ на элемент №10 альбома публикации: "
	const oldHeader = "Robin Sample (@id9000001 (@demo1)) → Alex (@alex)"
	const newHeader = "Robin Sample (demo1) → Alex (alex)"
	const external = "https://t.me/fixture_public_art"
	const body = oldHeader + "\nЯ написал: Пользователь Telegram. Открыл Telegram. @demo1 " + external
	const repairedBody = oldHeader + "\nЯ написал: Пользователь Telegram. Открыл Telegram. @demo1 @fixture_public_art"
	posts := repository.NewPostRepository(db)
	post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 1, GroupedID: 1,
		Text: "Исходная " + tgURL + " " + external, Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, []*domain.Media{{TelegramFileID: "123:601", TelegramMessageID: 601,
		TelegramFileType: domain.MediaTypePhoto, Status: domain.StatusCompleted}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE posts SET comment_mode = 'none' WHERE id = $1`, post.ID); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 201); err != nil {
		t.Fatal(err)
	}
	correct := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 3,
		Text: tgURL, Status: domain.StatusCompleted, CreatedAt: time.Unix(3, 0)}
	if err := posts.CreateWithMedia(ctx, correct, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, correct.ID, 300); err != nil {
		t.Fatal(err)
	}
	blocker := &domain.Post{TelegramChannelID: 456, VKGroupID: 10, TelegramMessageID: 1, Text: tgURL,
		Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, blocker, nil); err != nil {
		t.Fatal(err)
	}
	comments := repository.NewCommentRepository(db)
	comment := &domain.Comment{PostID: post.ID, TelegramMessageID: 2, ReplyContext: label + tgURL, TelegramHeader: oldHeader, Text: body,
		Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}
	if err := comments.Create(ctx, comment); err != nil {
		t.Fatal(err)
	}
	rows, err := comments.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("fixture comment: rows=%v error=%v", rows, err)
	}
	if err := comments.MarkCompleted(ctx, rows[0].ID, 202, nil, []int64{202, 203}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO historical_link_repairs
		(version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id, state)
		VALUES (1, 123, 9, 201, 202, 'done'), (2, 123, 9, 201, 202, 'done'), (1, 123, 9, 201, 0, 'done'), (3, 123, 9, 201, 203, 'done'), (4, 123, 9, 201, 202, 'done'), (5, 123, 9, 201, 202, 'done'), (5, 123, 9, 201, 203, 'done')`); err != nil {
		t.Fatal(err)
	}
	postKey, commentKey := [3]int64{9, 201, 0}, [3]int64{9, 201, 202}
	client := &historicalLinkFixtureVK{text: map[[3]int64]string{
		postKey:       "После ручной правки " + tgURL + ". " + external + ", внешняя https://t.me/elsewhere/5",
		commentKey:    oldHeader + "\n" + body + "\n\n" + label + tgURL,
		{9, 201, 203}: "Robin Sample (demo1) → Alex (@alex)",
		{9, 300, 0}:   vkURL,
	}}
	aliasChannel := int64(123)
	tg := &MockTGClient{ChannelHasUsernameFunc: func(id int64, username string) bool {
		return id == aliasChannel && username == "fixture_channel1"
	}}
	cfg := &config.Config{CommentMode: domain.CommentModeNone, ChannelMappings: map[int64]int64{123: 9, 456: 10}, VKRepairHistoricalLinks: true, VKRepairHistoricalLinksDryRun: true}
	journal := NewDocumentJournal(t.TempDir() + "/key")
	newService := func() *MigrationService {
		pool := openDB()
		svc := &MigrationService{documentJournal: journal, tgClient: tg, vkClient: client, postRepo: repository.NewPostRepository(pool),
			commentRepo: repository.NewCommentRepository(pool), cfg: cfg, log: nopLogger{}}
		svc.historicalLinks.setIdle(pair.TelegramChannelID, true)
		svc.historicalLinks.setIdle(other.TelegramChannelID, true)
		return svc
	}
	svc := newService()
	unblock := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE historical_link_repairs SET next_attempt_at = NOW()
			WHERE telegram_channel_id = 123 AND vk_group_id = 9 AND state = 'waiting' AND vk_comment_id = 0`); err != nil {
			t.Fatal(err)
		}
	}
	run := func(svc *MigrationService) error { return svc.SyncPostLinks(ctx, pair) }

	if err := run(svc); err != nil || client.reads != 0 || client.edits != 0 {
		t.Fatalf("other pair has an active queue: reads=%d edits=%d error=%v", client.reads, client.edits, err)
	}
	if err := posts.MarkCompleted(ctx, blocker.ID, 201); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		if err := run(svc); err != nil {
			t.Fatal(err)
		}
	}
	if client.reads != 4 || client.edits != 0 {
		t.Fatalf("dry-run reads=%d edits=%d", client.reads, client.edits)
	}

	candidate, err := posts.NextHistoricalLinkCandidate(ctx, pair, false)
	if err != nil || candidate == nil || candidate.CommentID != 203 || candidate.Version != 6 {
		t.Fatalf("newest eligible comment was not selected: candidate=%+v error=%v", candidate, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO historical_link_repairs
		(version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id, state, plan, next_attempt_at)
		VALUES (4, 123, 9, 201, 203, 'waiting', '{}', NOW() + INTERVAL '5 minutes')`); err != nil {
		t.Fatal(err)
	}

	candidate, err = posts.NextHistoricalLinkCandidate(ctx, pair, false)

	if err != nil || candidate == nil || candidate.CommentID != 202 {
		t.Fatalf("older pending plan did not block version 6 of comment 203: candidate=%+v error=%v", candidate, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM historical_link_repairs
		WHERE version = 4 AND telegram_channel_id = 123 AND vk_group_id = 9 AND vk_post_id = 201 AND vk_comment_id = 203`); err != nil {
		t.Fatal(err)
	}
	// Откладываем комментарии, чтобы сценарий потери ответа по-прежнему проверял правку поста.
	if _, err := db.ExecContext(ctx, `UPDATE historical_link_repairs
		SET state = 'waiting', next_attempt_at = NOW() + INTERVAL '5 minutes'
		WHERE telegram_channel_id = 123 AND vk_group_id = 9 AND vk_comment_id > 0 AND state = 'previewed'`); err != nil {
		t.Fatal(err)
	}
	cfg.CommentMode = domain.CommentModeDiscussion
	cfg.VKRepairHistoricalLinksDryRun = false
	client.unavailable = true
	if err := run(svc); err == nil || client.edits != 0 {
		t.Fatalf("unavailable target: edits=%d error=%v", client.edits, err)
	}
	unblock()
	client.unavailable = false
	client.loseReply = true
	if err := run(svc); err == nil || client.edits != 1 {
		t.Fatalf("lost response: edits=%d error=%v", client.edits, err)
	}
	var plan []byte
	if err := db.QueryRowContext(ctx, `SELECT plan FROM historical_link_repairs
		WHERE telegram_channel_id = 123 AND vk_group_id = 9 AND vk_comment_id = 0 AND state = 'waiting'`).Scan(&plan); err != nil || len(plan) == 0 {
		t.Fatalf("lost response did not preserve the plan: %v", err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE historical_link_repairs SET next_attempt_at = NOW()
		WHERE telegram_channel_id = 123 AND vk_group_id = 9 AND state = 'waiting'`); err != nil {
		t.Fatal(err)
	}
	aliasChannel = 456
	cfg.CommentMode = domain.CommentModeAll
	restarted := newService()
	for range 5 {
		if err := run(restarted); err != nil {
			t.Fatal(err)
		}
	}
	if client.edits != 3 || client.text[postKey] != "После ручной правки "+vkURL+". @fixture_public_art, внешняя https://t.me/elsewhere/5" ||
		client.text[commentKey] != newHeader+"\n"+repairedBody+"\n\n"+label+vkURL || client.text[[3]int64{9, 201, 203}] != newHeader {
		t.Fatalf("unexpected repaired records: edits=%d text=%v", client.edits, client.text)
	}

	var unchanged string
	err = db.QueryRowContext(ctx, `SELECT state FROM historical_link_repairs WHERE telegram_channel_id = 123
		AND vk_group_id = 9 AND vk_post_id = 300 AND vk_comment_id = 0`).Scan(&unchanged)
	if err != nil || unchanged != "unchanged" {
		t.Fatalf("already correct link: state=%q error=%v", unchanged, err)
	}

	fresh := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 5,
		Text: tgURL, Status: domain.StatusCompleted, CreatedAt: time.Unix(5, 0)}
	if err := posts.CreateWithMedia(ctx, fresh, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, fresh.ID, 301); err != nil {
		t.Fatal(err)
	}
	reads := client.reads
	if err := run(newService()); err != nil || client.reads != reads || client.edits != 3 {
		t.Fatalf("completed records checked again: reads=%d edits=%d error=%v", client.reads, client.edits, err)
	}
	late := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 6,
		Text: external, Status: domain.StatusCompleted, CreatedAt: time.Unix(6, 0)}
	if err := posts.CreateWithMedia(ctx, late, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, late.ID, 302); err != nil {
		t.Fatal(err)
	}

	lateKey := [3]int64{9, 302, 0}
	client.text[lateKey] = external
	const replyOnly = "→ Alex (@alex)"
	const replyBody = "Текст @alex"
	for _, id := range []int{7, 8} {
		comment := &domain.Comment{PostID: late.ID, TelegramMessageID: id, TelegramHeader: replyOnly,
			Text: replyBody, Status: domain.StatusPending, CreatedAt: time.Unix(int64(id), 0)}
		if err := comments.Create(ctx, comment); err != nil {
			t.Fatal(err)
		}
	}
	lateComments, err := comments.GetAllByPostID(ctx, late.ID)
	if err != nil || len(lateComments) != 2 {
		t.Fatalf("fixture comments: %v", err)
	}
	for i, comment := range lateComments {
		vkID := int64(303 + i)
		client.text[[3]int64{9, 302, vkID}] = replyOnly + "\n" + replyBody
		if err := comments.MarkCompleted(ctx, comment.ID, vkID, nil, []int64{vkID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := comments.BeginCommentPublication(ctx, lateComments[1].ID); err != nil {
		t.Fatal(err)
	}

	client.blockedComment = 303
	if err := run(newService()); err != nil {
		t.Fatal(err)
	}
	if client.blockedChecks != 1 || client.edits != 4 || client.text[lateKey] != "@fixture_public_art" {
		t.Fatalf("uneditable comment stalled the batch or was retried: checks=%d edits=%d", client.blockedChecks, client.edits)
	}
	client.blockedComment = 0
	if _, err := db.ExecContext(ctx, `UPDATE historical_link_repairs SET next_attempt_at = NOW()
		WHERE telegram_channel_id = 123 AND vk_group_id = 9 AND vk_comment_id = 303 AND state = 'waiting'`); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		if err := run(newService()); err != nil {
			t.Fatal(err)
		}
	}
	if client.text[lateKey] != "@fixture_public_art" || client.edits != 5 ||
		client.text[[3]int64{9, 302, 303}] != "→ Alex (alex)\n"+replyBody ||
		client.text[[3]int64{9, 302, 304}] != replyOnly+"\n"+replyBody {
		t.Fatal("late publication or reply-only signature was repaired incorrectly")
	}

	if err := posts.StartHistoricalLinkSweep(ctx, other); err != nil {
		t.Fatal(err)
	}
	candidate, err = posts.NextHistoricalLinkCandidate(ctx, other, false)
	if err != nil || candidate == nil || !strings.Contains(candidate.Text, tgURL) {
		t.Fatalf("progress crossed pairs: candidate=%+v error=%v", candidate, err)
	}
}

func TestHistoricalLinkGateCancelsRepairWhenMigrationResumes(t *testing.T) {
	ctx := t.Context()
	gate := &historicalLinkGate{}
	mappings := map[int64]int64{123: 9, 456: 10}
	gate.setIdle(123, true)
	gate.setIdle(456, true)
	runCtx, done := gate.start(ctx, mappings)
	if done == nil {
		t.Fatal("repair did not start while all pairs were idle")
	}
	defer done()

	gate.setIdle(456, false)

	if !errors.Is(runCtx.Err(), context.Canceled) {
		t.Fatal("repair was not cancelled when migration resumed")
	}
}

type historicalLinkLog struct {
	nopLogger
	line string
}

func (l *historicalLinkLog) Warn(msg string, fields ...any) {
	l.line = fmt.Sprint(msg, fields)
}

func TestHistoricalLinkIdleContextLog(t *testing.T) {
	for _, reason := range []string{"canceled", "deadline_exceeded"} {
		t.Run(reason, func(t *testing.T) {
			db := sql.OpenDB(linkEditConnector{})
			defer db.Close()
			log := &historicalLinkLog{}
			s := MigrationService{cfg: &config.Config{ChannelMappings: map[int64]int64{1: 9}}, postRepo: repository.NewPostRepository(db), log: log}
			s.historicalLinks.setIdle(1, true)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if reason == "deadline_exceeded" {
				ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer cancel()
			}

			err := s.repairHistoricalLinks(ctx, domain.ChannelMapping{TelegramChannelID: 1, VKGroupID: 9})

			if !errors.Is(err, ctx.Err()) || !strings.Contains(log.line, "stage idle") || !strings.Contains(log.line, "reason "+reason) {
				t.Fatalf("err=%v log=%q", err, log.line)
			}
		})
	}
}

func (l *historicalLinkLog) Info(msg string, fields ...any) {
	l.line = fmt.Sprint(msg, fields)
}

func TestHistoricalLinkAttemptLog(t *testing.T) {
	secret := errors.New("access_token=private access_key=private request=private")
	challenge := &vk.CaptchaError{Method: "wall.editComment", SID: "privateSID", RedirectURI: "https://private", Image: "privateImage"}
	wrapped := fmt.Errorf("private: %w", challenge)
	for _, test := range []struct {
		stage, state         string
		err, runErr, saveErr error
		want                 string
	}{
		{"vk_apply", "waiting", wrapped, nil, nil, "vk_method wall.editComment reason captcha"},
		{"vk_read", "waiting", &vk.CaptchaError{Method: "wall.getById?private"}, nil, nil, "reason captcha"},
		{"idle", "waiting", nil, nil, nil, "reason queue_busy"},
		{"lock", "waiting", secret, nil, nil, "reason lock_failed"},
		{"vk_target", "waiting", secret, nil, nil, "reason vk_error"},
		{"save_plan", "waiting", secret, nil, nil, "reason save_plan_failed"},
		{"vk_apply", "unsaved", nil, nil, secret, "save_result failed reason save_failed"},
		{"vk_apply", "unsaved", wrapped, nil, secret, "vk_method wall.editComment save_result failed reason captcha"},
		{"lock", "unsaved", secret, context.DeadlineExceeded, nil, "reason deadline_exceeded"},
		{"vk_apply", "unsaved", nil, context.Canceled, nil, "reason canceled"},
		{"vk_apply", "conflict", vk.ErrLinkRepairStateConflict, nil, nil, "reason state_mismatch"},
		{"vk_apply", "conflict", vk.ErrLinkRepairTextConflict, nil, nil, "reason text_mismatch"},
		{"vk_apply", "done", nil, nil, nil, "state done"},
	} {
		t.Run(test.want, func(t *testing.T) {
			log := &historicalLinkLog{}
			s := MigrationService{log: log}
			candidate := &repository.HistoricalLinkCandidate{Version: 6, PostID: 21, CommentID: 22, Text: "private", Plan: []byte("private")}
			attempt := historicalLinkAttempt{candidate: candidate, stage: test.stage, state: test.state, err: test.err}
			if test.state == "unsaved" {
				attempt.state = "waiting"
			}

			s.logHistoricalLinkAttempt(domain.ChannelMapping{VKGroupID: 9}, attempt, test.runErr, test.saveErr)

			for _, field := range []string{"vk_group_id 9", "version 6", "vk_post_id 21", "vk_comment_id 22", "stage " + test.stage, "state " + test.state, test.want} {
				if !strings.Contains(log.line, field) || strings.Contains(log.line, "private") {
					t.Fatalf("unexpected diagnostic: %s", log.line)
				}
			}
		})
	}

	err := historicalLinkError{errors.Join(wrapped, secret)}

	var got *vk.CaptchaError
	if strings.Contains(err.Error(), "private") || !errors.As(err, &got) || got != challenge || !errors.Is(err, secret) {
		t.Fatal("unsafe or lost worker error")
	}
}
