package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func runCommentPhoto(ctx context.Context, log logger.Logger, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	channel := flags.Int64("channel-id", 0, "configured Telegram channel ID")
	post := flags.Int64("post-id", 0, "internal post ID")
	tgPost := flags.Int("tg-post-id", 0, "Telegram post message ID")
	vkPost := flags.Int64("vk-post-id", 0, "VK post ID")
	comment := flags.Int64("comment-id", 0, "internal comment ID")
	tgMedia := flags.Int("tg-media-id", 0, "Telegram attachment message ID")
	index := flags.Int("index", -1, "zero-based attachment index within that message")
	reason := flags.String("reason", "", "reason for exclusion")
	if err := flags.Parse(args); err != nil {
		return err
	}

	restore := command == "restore-comment-photo"
	if flags.NArg() != 0 || *channel == 0 || *post <= 0 || *tgPost <= 0 || *vkPost <= 0 || *comment <= 0 || *tgMedia <= 0 ||
		*index < 0 || !restore && *reason == "" {
		return errors.New("exact channel, post, comment and media identifiers, attachment index and exclusion reason are required")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	application, err := app.New(cfg, log)
	if err != nil {
		return err
	}
	defer application.Close()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	return application.ManageCommentPhoto(ctx, *channel, *post, *vkPost, *comment, *tgPost,
		fmt.Sprintf("%d:%d", *tgMedia, *index), *reason, restore)
}
