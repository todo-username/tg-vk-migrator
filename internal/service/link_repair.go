package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

// LinkRepairRequest ограничивает ремонт одной ссылкой в одной записи VK.
type LinkRepairRequest struct {
	Conflict        *HistoricalConflict `json:"historical_conflict,omitempty"`
	ChannelID       int64               `json:"telegram_channel_id"`
	GroupID         int64               `json:"vk_group_id"`
	PostID          int64               `json:"vk_post_id"`
	CommentID       int64               `json:"vk_comment_id"`
	TelegramURL     string              `json:"telegram_url"`
	ChannelUsername string              `json:"telegram_channel_username"`
	ExpectedText    string              `json:"expected_text"`
	ExpectedVKState string              `json:"expected_vk_state"`
}

type linkRepairVK interface {
	CheckWallPost(context.Context, int64, int64) error
	RepairPublishedText(ctx context.Context, groupID, postID, commentID int64, previous, desired, expectedState string, carousel, apply bool) (string, bool, error)
}

// RepairPublishedLink сверяет локальное сопоставление и редактирует существующую запись.
func RepairPublishedLink(ctx context.Context, posts *repository.PostRepository, comments *repository.CommentRepository, client linkRepairVK,
	mapping domain.ChannelMapping, request LinkRepairRequest, apply bool) (desired, state string, changed bool, err error) {
	if request.ChannelID == 0 || request.GroupID <= 0 || request.PostID <= 0 || request.CommentID < 0 ||
		mapping.TelegramChannelID != request.ChannelID || mapping.VKGroupID != request.GroupID {
		return "", "", false, errors.New("invalid or unconfigured Telegram → VK pair or VK record ID")
	}

	ref := parseTelegramPostLink(request.TelegramURL)
	if ref.messageID <= 0 || (ref.channelID != telegram.RawChannelID(mapping.TelegramChannelID) &&
		(ref.username == "" || !strings.EqualFold(ref.username, request.ChannelUsername))) {
		return "", "", false, errors.New("Telegram URL does not belong to the requested channel")
	}
	targetID, err := posts.FindPublishedVKPost(ctx, mapping, ref.messageID)
	if err != nil {
		return "", "", false, err
	}
	if targetID == 0 {
		return "", "", false, errors.New("Telegram URL has no published VK target in this pair")
	}

	if apply && request.ExpectedVKState == "" {
		return "", "", false, errors.New("apply requires expected_vk_state from a dry-run")
	}

	link := fmt.Sprintf("https://vk.ru/wall-%d_%d", mapping.VKGroupID, targetID)
	matched := false
	desired = textURL.ReplaceAllStringFunc(request.ExpectedText, func(raw string) string {
		url := strings.TrimRight(raw, ".,!?;:'…*_~`|")
		if url != request.TelegramURL {
			return raw
		}
		matched = true
		return link + raw[len(url):]
	})
	if !matched || desired == request.ExpectedText {
		return "", "", false, errors.New("expected text does not contain the exact Telegram URL")
	}

	var attempt historicalLinkAttempt
	state, changed, err = attempt.repairLinkPlan(ctx, posts, comments, client, mapping, request.PostID, request.CommentID,
		linkRepairPlan{Previous: request.ExpectedText, Desired: desired, State: request.ExpectedVKState,
			Targets: []linkRepairTarget{{GroupID: mapping.VKGroupID, PostID: targetID}}}, apply)

	return desired, state, changed, err
}

type linkRepairTarget struct {
	GroupID int64
	PostID  int64
}

type linkRepairPlan struct {
	Previous         string
	Desired          string
	State            string
	Targets          []linkRepairTarget
	HeaderChanged    bool
	OriginalPlan     json.RawMessage `json:",omitempty"`
	ReceiptCommentID int64           `json:",omitempty"`
	ReceiptIdentity  string          `json:",omitempty"`
	ReceiptReply     int             `json:",omitempty"`
}

func (attempt *historicalLinkAttempt) repairLinkPlan(ctx context.Context, posts *repository.PostRepository, comments commentRepository, client linkRepairVK,
	mapping domain.ChannelMapping, vkPostID, vkCommentID int64, plan linkRepairPlan, apply bool) (string, bool, error) {
	attempt.stage = "record"
	postID, _, err := posts.LinkRepairRecord(ctx, mapping, vkPostID, vkCommentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, errors.New("VK record is outside the pair, incomplete or has a pending edit")
	}

	if err != nil {
		return "", false, err
	}

	attempt.stage = "lock"
	_, unlock, err := comments.LockPost(ctx, postID)
	if err != nil {
		return "", false, err
	}
	defer unlock()

	attempt.stage = "recheck"
	lockedID, carousel, err := posts.LinkRepairRecord(ctx, mapping, vkPostID, vkCommentID)
	if err != nil || lockedID != postID {
		return "", false, errors.Join(errors.New("VK record changed while starting repair"), err)
	}

	if plan.ReceiptCommentID != 0 {
		id, ref, err := posts.SingleCommentReceipt(ctx, postID, vkCommentID, plan.ReceiptReply)
		if err != nil || id != plan.ReceiptCommentID || vk.SingleRepairIdentity(ref) != plan.ReceiptIdentity || plan.ReceiptIdentity == "" {
			return "", false, errors.New("historical comment receipt changed")
		}

		ctx, err = commentPhotoContext(ctx, comments, id, []string{ref})
		if err != nil {
			return "", false, err
		}
	}

	attempt.stage = "vk_target"
	for _, target := range plan.Targets {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}

		if err := client.CheckWallPost(ctx, target.GroupID, target.PostID); err != nil {
			return "", false, fmt.Errorf("verify target of Telegram URL: %w", err)
		}
	}

	attempt.stage = "vk_preview"
	if apply {
		attempt.stage = "vk_apply"
	}

	repair := func(write bool) (string, bool, error) {
		return client.RepairPublishedText(ctx, mapping.VKGroupID, vkPostID, vkCommentID, plan.Previous, plan.Desired, plan.State, carousel, write)
	}
	if !attempt.recovering {
		return repair(apply)
	}

	err = posts.ConfirmHistoricalEdit(ctx, mapping, attempt.candidate, attempt.hold, func(done bool) error {
		write := apply && !done && !attempt.hold
		_, changed, err := repair(write)
		if err != nil {
			return err
		}

		if !write && changed {
			return errHistoricalNotApplied
		}

		return nil
	})

	return "", false, err
}
