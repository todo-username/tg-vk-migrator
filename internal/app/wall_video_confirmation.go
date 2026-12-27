package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/vk"
)

// ConfirmWallVideoPlayback записывает ручную проверку одной квитанции неопубликованного поста.
func ConfirmWallVideoPlayback(ctx context.Context, cfg *config.Config, log logger.Logger, postID, mediaID int64, video string) error {
	if postID <= 0 || mediaID <= 0 || video == "" || vk.WallVideoIdentity(video) != video {
		return errors.New("post ID, media ID and exact VK video identity without access key are required")
	}

	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return errors.New("DATABASE_URL is required for PostgreSQL")
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()

	repo := repository.NewMediaRepository(db)
	receipt, err := repo.WallVideoConfirmationTarget(ctx, postID, mediaID)
	if err != nil {
		return err
	}

	ref := "video" + receipt
	if vk.WallVideoIdentity(ref) != video {
		return fmt.Errorf("media %d of post %d points to a different VK video", mediaID, postID)
	}

	client, err := newVKClient(cfg, log)
	if err != nil {
		return err
	}

	if _, err := client.CheckWallVideo(ctx, ref, false); err != nil && !errors.Is(err, vk.ErrWallVideoUnverified) {
		return fmt.Errorf("VK did not allow confirmation of %s: %w", video, err)
	}

	return repo.ConfirmWallVideoPlayback(ctx, postID, mediaID, receipt)
}
