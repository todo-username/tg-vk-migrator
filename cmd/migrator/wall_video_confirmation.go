package main

import (
	"context"
	"errors"
	"flag"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func runWallVideoConfirmation(ctx context.Context, log logger.Logger, args []string) error {
	flags := flag.NewFlagSet("confirm-wall-video-playback", flag.ContinueOnError)
	postID := flags.Int64("post-id", 0, "internal post ID")
	mediaID := flags.Int64("media-id", 0, "internal media ID")
	video := flags.String("video", "", "exact VK video identity without access key, for example video-9_42")
	played := flags.Bool("played", false, "confirm that you played this exact video in VK")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *postID <= 0 || *mediaID <= 0 || *video == "" || vk.WallVideoIdentity(*video) != *video || !*played {
		return errors.New("confirm-wall-video-playback requires --post-id, --media-id, --video without access key and --played")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := app.ConfirmWallVideoPlayback(ctx, cfg, log, *postID, *mediaID, *video); err != nil {
		return err
	}

	log.Info("Wall video playback confirmed", "post_id", *postID, "media_id", *mediaID, "video", *video)

	return nil
}
