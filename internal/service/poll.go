package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type pollRepository interface {
	BeginPoll(context.Context, int64) (attachment string, err error)
	SavePoll(context.Context, int64, string) error
	CancelPoll(context.Context, int64) error
}

func (s *MigrationService) preparePoll(ctx context.Context, repo pollRepository, post *domain.Post) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	attachment, err := repo.BeginPoll(ctx, post.ID)
	if err != nil || attachment != "" {
		return attachment, err
	}

	if err := ctx.Err(); err != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		return "", errors.Join(err, repo.CancelPoll(saveCtx, post.ID))
	}

	poll := post.Poll
	attachment, err = s.vkClient.CreatePoll(ctx, post.VKGroupID, poll.Question, poll.Options, poll.AllowMultiple, poll.Anonymous, poll.RevotingDisabled, poll.EndDate)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err != nil {
		if vk.PublicationRejected(err) {
			err = errors.Join(err, repo.CancelPoll(saveCtx, post.ID))
		}

		return "", fmt.Errorf("create VK poll for post %d: %w", post.ID, err)
	}

	if attachment == "" {
		return "", fmt.Errorf("VK did not confirm poll ID for post %d", post.ID)
	}

	if err := s.retryOperation(saveCtx, func() error { return repo.SavePoll(saveCtx, post.ID, attachment) }); err != nil {
		return "", fmt.Errorf("save VK poll %s for post %d: %w", attachment, post.ID, err)
	}

	return attachment, nil
}
