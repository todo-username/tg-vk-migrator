package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func runAlbumPhoto(ctx context.Context, log logger.Logger, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	mediaID := flags.Int64("media-id", 0, "internal media ID")
	tgPostID := flags.Int("tg-post-id", 0, "Telegram post message ID")
	if command == "exclude-album-photo" {
		postID := flags.Int64("post-id", 0, "internal post ID")
		tgMediaID := flags.Int("tg-media-id", 0, "Telegram photo message ID")
		reason := flags.String("reason", "", "reason for manual exclusion")
		if err := flags.Parse(args); err != nil {
			return err
		}

		if flags.NArg() != 0 {
			return errors.New("unexpected positional argument")
		}

		cfg, err := config.Load()
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		if err := app.ExcludeAlbumPhoto(ctx, cfg, *postID, *mediaID, *tgPostID, *tgMediaID, *reason); err != nil {
			return err
		}

		log.Info("Album photo exclusion approved", "post_id", *postID, "media_id", *mediaID, "reason", *reason)

		return nil
	}

	localFile := flags.String("local-file", "", "manually verified local JPEG or PNG of the excluded Telegram photo")
	preview := flags.Bool("preview-copies", false, "show unavailable photo sources and published copies without restoring")
	var review vk.AlbumPhotoReview
	flags.Func("confirm-copies", "confirm the exact album preview", func(value string) error {
		data, err := hex.DecodeString(value)
		if err != nil || len(data) != 32 {
			return errors.New("expected the album preview hash")
		}

		review.Confirmation = value

		return nil
	})
	channelID := flags.Int64("channel-id", 0, "configured Telegram channel ID")
	vkPostID := flags.Int64("vk-post-id", 0, "existing VK post ID")
	if err := flags.Parse(args); err != nil {
		return err
	}

	if *preview && review.Confirmation != "" {
		return errors.New("choose either --preview-copies or --confirm-copies")
	}

	if *preview && *localFile != "" {
		return errors.New("--local-file cannot be used with --preview-copies")
	}

	if *localFile != "" {
		ctx = service.WithAlbumPhotoLocalFile(ctx, *localFile)
	}

	if *preview || review.Confirmation != "" {
		ctx = vk.WithAlbumPhotoReview(ctx, &review)
	}

	if flags.NArg() != 0 || *channelID == 0 || *vkPostID <= 0 || *tgPostID <= 0 || *mediaID <= 0 {
		return errors.New("restore-album-photo requires --channel-id, --vk-post-id, --tg-post-id and --media-id")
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

	if err := application.RestoreAlbumPhoto(ctx, *channelID, *tgPostID, *mediaID, *vkPostID); err != nil {
		return err
	}

	if *preview && review.State != "" {
		fmt.Printf("telegram_message_id=%d position=%d\n", review.Message, review.Position+1)
		for _, pair := range review.Copies {
			fmt.Println(pair)
		}
		fmt.Println("album_state=" + review.State)
	}

	return nil
}
