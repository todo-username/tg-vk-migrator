package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestHistoricalConflictApprovalScope(t *testing.T) {
	pair := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	candidate := &repository.HistoricalLinkCandidate{Version: 5, PostID: 201, CommentID: 202, Plan: []byte(`{"State":"first"}`)}
	approval := conflictApproval(pair, candidate, 1, "state", true)

	otherReceipt := conflictApproval(pair, candidate, 2, "state", true)
	otherText := conflictApproval(pair, candidate, 1, "state", false)
	otherState := conflictApproval(pair, candidate, 1, "changed", true)
	candidate.Plan = []byte(`{"State":"second"}`)
	otherPlan := conflictApproval(pair, candidate, 1, "state", true)

	if approval == otherReceipt || approval == otherText || approval == otherState || approval == otherPlan {
		t.Fatal("confirmation is not bound to the exact plan and verified comment")
	}
}

func TestHistoricalConflictApprovalOnIsolatedPostgres(t *testing.T) {
	ctx := t.Context()
	db := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	posts, comments := repository.NewPostRepository(db), repository.NewCommentRepository(db)
	pair := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 1, Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 201); err != nil {
		t.Fatal(err)
	}
	if err := comments.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 2, Text: "Автор",
		Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE comments SET status='completed', vk_comment_id=202,
		vk_comment_ids='[202]', vk_attachment='doc-9_6' WHERE post_id=$1`, post.ID); err != nil {
		t.Fatal(err)
	}
	plan, err := json.Marshal(linkRepairPlan{Previous: "Автор", Desired: "Адресат", State: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	candidate := &repository.HistoricalLinkCandidate{Version: 5, PostID: 201, CommentID: 202, Plan: plan}
	if err := posts.SaveHistoricalLinkRepair(ctx, pair, candidate, "conflict"); err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getComment" {
			t.Fatal("unexpected mutation or lookup")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"response":{"items":[{"id":202,"post_id":201,"owner_id":-9,"text":"Автор",
			"attachments":[{"type":"doc","doc":{"owner_id":-9,"id":6,"access_key":"private"}}]}]}}`)
	})
	limiter := ratelimiter.New(100)
	t.Cleanup(limiter.Stop)
	client := vk.NewClient(vk.StaticToken("fixture"), limiter, &historicalLinkLog{})
	key := NewDocumentJournal(filepath.Join(t.TempDir(), "key"))
	request := LinkRepairRequest{ChannelID: 123, GroupID: 9, PostID: 201, CommentID: 202,
		Conflict: &HistoricalConflict{Version: 5, Reply: new(int), Parents: []int{}}}
	run := func(apply bool) (string, bool, error) {
		return ReviewHistoricalConflict(ctx, posts, comments, client, key, pair, request, apply)
	}

	preview, changed, previewErr := run(false)
	_, _, missingErr := run(true)
	request.ExpectedVKState = preview
	_, _, applyErr := run(true)
	_, _, replayErr := run(true)

	if !changed || previewErr != nil || missingErr == nil || applyErr != nil || replayErr == nil {
		t.Fatalf("preview=%v missing=%v apply=%v replay=%v", previewErr, missingErr, applyErr, replayErr)
	}
	var preserved bool
	if err := db.QueryRowContext(ctx, `SELECT state='waiting' AND plan->'OriginalPlan'=$1::jsonb
		AND plan->>'State' LIKE 'v2:%' AND plan::text NOT LIKE '%private%' FROM historical_link_repairs`, string(plan)).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("original plan not preserved: %v", err)
	}
}
