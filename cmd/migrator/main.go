package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func main() {
	log := logger.NewLogger()
	defer log.Sync()

	if len(os.Args) > 1 && (os.Args[1] == "backfill-comments" || os.Args[1] == "migrate-story" || os.Args[1] == "repair-link" ||
		os.Args[1] == "exclude-album-photo" || os.Args[1] == "restore-album-photo" || os.Args[1] == "restore-wall-video" ||
		os.Args[1] == "confirm-wall-video-playback" ||
		os.Args[1] == "exclude-comment-photo" || os.Args[1] == "restore-comment-photo" || os.Args[1] == "vk-document-captcha" ||
		os.Args[1] == "vk-historical-captcha" || os.Args[1] == "export-document-gif" || os.Args[1] == "adopt-document-gif") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := runCommand(ctx, log, os.Args[1], os.Args[2:]); err != nil {
			log.Fatal("Migration command failed", "command", os.Args[1], "error", err)
		}

		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatal("Failed to load configuration", "error", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	application, err := app.New(cfg, log)
	if err != nil {
		log.Fatal("Failed to initialize application", "error", err)
	}

	defer application.Close()

	if err := application.Start(ctx); err != nil {
		log.Error("Failed to start application", "error", err)
		application.Close()

		// Пауза между запусками защищает от FLOOD_WAIT при частых переподключениях и повторном переборе диалогов после автоматического перезапуска Docker.
		time.Sleep(time.Minute)

		os.Exit(1)
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	<-sigChan
	log.Info("Shutdown signal received, gracefully stopping...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	cancel()

	application.Shutdown(shutdownCtx)
	log.Info("Application stopped successfully")
}

func runCommand(ctx context.Context, log logger.Logger, command string, args []string) error {
	if command == "confirm-wall-video-playback" {
		return runWallVideoConfirmation(ctx, log, args)
	}

	if command == "restore-wall-video" {
		return runWallVideoRepair(ctx, log, args)
	}

	if command == "adopt-document-gif" {
		return runAdoptDocumentGIF(ctx, log, args)
	}

	if command == "export-document-gif" {
		return runExportDocumentGIF(ctx, args)
	}

	if command == "vk-historical-captcha" {
		return runHistoricalCaptcha(ctx, log, args)
	}

	if command == "vk-document-captcha" {
		return runDocumentCaptcha(ctx, log, args)
	}

	if command == "exclude-album-photo" || command == "restore-album-photo" {
		return runAlbumPhoto(ctx, log, command, args)
	}

	if command == "exclude-comment-photo" || command == "restore-comment-photo" {
		return runCommentPhoto(ctx, log, command, args)
	}

	if command == "repair-link" {
		return runLinkRepair(ctx, log, args)
	}

	var channelID int64
	var messageID int
	var force bool

	// Флаг --force допустим до и после позиционных аргументов.
	for i := 0; i < len(args); i++ {
		if args[i] == "--force" {
			force = true
		} else {
			if channelID == 0 {
				var err error
				channelID, err = strconv.ParseInt(args[i], 10, 64)
				if err != nil || channelID == 0 {
					return fmt.Errorf("invalid Telegram channel ID %q", args[i])
				}
			} else if messageID == 0 {
				var err error
				messageID, err = strconv.Atoi(args[i])
				if err != nil || messageID <= 0 {
					return fmt.Errorf("invalid Telegram message ID %q", args[i])
				}
			}
		}
	}

	if channelID == 0 || messageID == 0 {
		return fmt.Errorf("usage: migrator %s [--force] <telegram_channel_id> <telegram_message_or_story_id>", command)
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

	if command == "migrate-story" {
		id, err := application.MigrateStory(ctx, channelID, messageID)
		if err != nil {
			return err
		}

		if id == 0 {
			return fmt.Errorf("story %d is currently reserved or awaiting retry", messageID)
		}
		log.Info("Story available in VK", "telegram_story_id", messageID, "vk_story_id", id)

		return nil
	}

	if err := application.BackfillComments(ctx, channelID, messageID, force); err != nil {
		return err
	}
	log.Info("Comment backfill finished", "telegram_channel_id", channelID, "telegram_message_id", messageID)

	return nil
}
