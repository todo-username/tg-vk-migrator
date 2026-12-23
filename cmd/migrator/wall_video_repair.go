package main

import (
	"context"
	"errors"
	"flag"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func runWallVideoRepair(ctx context.Context, log logger.Logger, args []string) error {
	flags := flag.NewFlagSet("restore-wall-video", flag.ContinueOnError)
	var request service.WallVideoRepair
	channel := flags.Int64("channel-id", 0, "configured Telegram channel ID")
	flags.IntVar(&request.PostMessage, "tg-post-id", 0, "first Telegram message in the post")
	flags.IntVar(&request.MediaMessage, "tg-media-id", 0, "Telegram message containing the video")
	flags.Int64Var(&request.MediaID, "media-id", 0, "internal media ID")
	flags.Int64Var(&request.PostID, "vk-post-id", 0, "existing VK post ID")
	flags.StringVar(&request.WallVideo, "wall-video", "", "exact current wall attachment without access key")
	flags.StringVar(&request.LocalFile, "local-file", "", "verified local source for a new upload")
	flags.BoolVar(&request.Adopt, "adopt", false, "save the verified video already on the wall")
	flags.BoolVar(&request.ConfirmMissing, "confirm-missing", false, "confirm independently checked unavailability when video.get omits the object")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *channel == 0 || request.PostMessage <= 0 || request.MediaMessage <= 0 ||
		request.MediaID <= 0 || request.PostID <= 0 || request.WallVideo == "" ||
		(request.Adopt && (request.LocalFile != "" || request.ConfirmMissing)) {
		return errors.New("restore-wall-video requires the configured channel, Telegram post and video IDs, internal media ID, VK post ID and wall video")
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

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := application.RepairWallVideo(ctx, *channel, request); err != nil {
		return err
	}

	log.Info("Wall video mapping verified", "vk_post_id", request.PostID, "media_id", request.MediaID)

	return nil
}
