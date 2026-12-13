package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
)

// HistoricalConflict ограничивает подтверждение одной частью комментария с известной цепочкой ответов.
type HistoricalConflict struct {
	Version int   `json:"version"`
	Reply   *int  `json:"reply"`
	Parents []int `json:"parents_stack"`
}

func conflictApproval(mapping domain.ChannelMapping, candidate *repository.HistoricalLinkCandidate, localID int64, state string, changed bool) string {
	data := fmt.Sprintf("%d/%d/%d/%d/%d/%d/%s/%t/%s", mapping.TelegramChannelID, mapping.VKGroupID, candidate.Version,
		candidate.PostID, candidate.CommentID, localID, state, changed, candidate.Plan)

	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

// ReviewHistoricalConflict не редактирует VK. Подтверждённый план проходит обычную сверку воркера и CAPTCHA.
func ReviewHistoricalConflict(ctx context.Context, posts *repository.PostRepository, comments *repository.CommentRepository,
	client *vk.Client, key *DocumentJournal, mapping domain.ChannelMapping, request LinkRepairRequest, apply bool) (string, bool, error) {
	check := request.Conflict
	if check == nil || check.Version < 5 || check.Version > 6 || request.PostID <= 0 || request.CommentID <= 0 ||
		check.Reply == nil || *check.Reply < 0 || check.Parents == nil || request.ExpectedText != "" || request.TelegramURL != "" ||
		request.ChannelUsername != "" || mapping.TelegramChannelID != request.ChannelID || mapping.VKGroupID != request.GroupID {
		return "", false, errors.New("expected a single historical comment, version, reply and parents_stack")
	}

	journal, err := key.lockHistorical()
	if err != nil {
		return "", false, err
	}
	defer journal.dir.Close()

	if entry, err := journal.read(); err != nil || entry != nil {
		return "", false, errors.New("resolve the historical journal first")
	}

	postID, _, err := posts.LinkRepairRecord(ctx, mapping, request.PostID, request.CommentID)
	if err != nil {
		return "", false, err
	}

	_, unlock, err := comments.LockPost(ctx, postID)
	if err != nil {
		return "", false, err
	}
	defer unlock()

	locked, carousel, err := posts.LinkRepairRecord(ctx, mapping, request.PostID, request.CommentID)
	if err != nil || locked != postID {
		return "", false, errors.New("historical comment changed")
	}

	candidate := &repository.HistoricalLinkCandidate{Version: check.Version, PostID: request.PostID, CommentID: request.CommentID}
	if err := posts.HistoricalConflictPlan(ctx, mapping, candidate); err != nil {
		return "", false, err
	}

	var plan linkRepairPlan
	if json.Unmarshal(candidate.Plan, &plan) != nil || len(plan.State) != 64 || len(plan.OriginalPlan) != 0 || plan.ReceiptCommentID != 0 {
		return "", false, errors.New("expected an original historical plan")
	}

	if _, err := hex.DecodeString(plan.State); err != nil {
		return "", false, errors.New("invalid historical state")
	}

	localID, ref, err := posts.SingleCommentReceipt(ctx, postID, request.CommentID, *check.Reply)
	if err != nil {
		return "", false, err
	}

	ctx, err = commentPhotoContext(ctx, comments, localID, []string{ref})
	if err != nil {
		return "", false, err
	}

	state, changed, err := client.PreviewCommentRepair(ctx, mapping.VKGroupID, request.PostID, request.CommentID,
		plan.Previous, plan.Desired, ref, *check.Reply, check.Parents, carousel)
	if err != nil {
		return "", false, err
	}

	approval := conflictApproval(mapping, candidate, localID, state, changed)
	if !apply {
		return approval, changed, nil
	}

	if approval != request.ExpectedVKState {
		return "", false, errors.New("repeat historical preview and confirm its exact vk_state")
	}

	plan.OriginalPlan, plan.State, plan.ReceiptCommentID = candidate.Plan, state, localID
	plan.ReceiptIdentity, plan.ReceiptReply = vk.SingleRepairIdentity(ref), *check.Reply
	data, err := json.Marshal(plan)
	if err != nil {
		return "", false, err
	}

	return approval, changed, posts.ApproveHistoricalConflict(ctx, mapping, candidate, data, changed)
}
