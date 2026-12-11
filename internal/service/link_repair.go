package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

// LinkRepairRequest ограничивает ремонт одной ссылкой в одной записи VK.
type LinkRepairRequest struct {
	ChannelID       int64  `json:"telegram_channel_id"`
	GroupID         int64  `json:"vk_group_id"`
	PostID          int64  `json:"vk_post_id"`
	CommentID       int64  `json:"vk_comment_id"`
	TelegramURL     string `json:"telegram_url"`
	ChannelUsername string `json:"telegram_channel_username"`
	ExpectedText    string `json:"expected_text"`
	ExpectedVKState string `json:"expected_vk_state"`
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

	postID, _, err := posts.LinkRepairRecord(ctx, mapping, request.PostID, request.CommentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, errors.New("VK record is outside the pair, incomplete or has a pending edit")
	}
	if err != nil {
		return "", "", false, err
	}

	_, unlock, err := comments.LockPost(ctx, postID)
	if err != nil {
		return "", "", false, err
	}
	defer unlock()
	lockedID, carousel, err := posts.LinkRepairRecord(ctx, mapping, request.PostID, request.CommentID)
	if err != nil || lockedID != postID {
		return "", "", false, errors.Join(errors.New("VK record changed while starting repair"), err)
	}

	if err := client.CheckWallPost(ctx, mapping.VKGroupID, targetID); err != nil {
		return "", "", false, fmt.Errorf("verify target of Telegram URL: %w", err)
	}
	state, changed, err = client.RepairPublishedText(ctx, mapping.VKGroupID, request.PostID, request.CommentID, request.ExpectedText, desired, request.ExpectedVKState, carousel, apply)
	return desired, state, changed, err
}
