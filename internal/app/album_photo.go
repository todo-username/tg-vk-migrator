package app

import (
	"context"
	"database/sql"
	"errors"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
)

// ExcludeAlbumPhoto записывает ручное разрешение без подключения к Telegram и VK.
func ExcludeAlbumPhoto(ctx context.Context, cfg *config.Config, postID, mediaID int64, postMessage, mediaMessage int, reason string) error {
	if cfg.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required for PostgreSQL")
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()

	return repository.NewMediaRepository(db).ExcludeAlbumPhoto(ctx, postID, mediaID, postMessage, mediaMessage, reason)
}

func (a *App) RestoreAlbumPhoto(ctx context.Context, channelID int64, messageID int, mediaID, vkPostID int64) error {
	groupID, ok := a.cfg.ChannelMappings[channelID]
	if !ok || groupID <= 0 {
		return errors.New("requested Telegram → VK pair is not configured")
	}

	return a.migrationService.RestoreAlbumPhoto(ctx, domain.ChannelMapping{
		TelegramChannelID: channelID, VKGroupID: groupID,
	}, messageID, mediaID, vkPostID)
}

func (a *App) ManageCommentPhoto(ctx context.Context, channelID, postID, vkPostID, commentID int64, messageID int, slot, reason string, restore bool) error {
	groupID, ok := a.cfg.ChannelMappings[channelID]
	if !ok || groupID <= 0 {
		return errors.New("requested Telegram → VK pair is not configured")
	}

	return a.migrationService.ManageCommentPhoto(ctx, domain.ChannelMapping{
		TelegramChannelID: channelID, VKGroupID: groupID,
	}, postID, vkPostID, commentID, messageID, slot, reason, restore)
}

func (a *App) RepairWallVideo(ctx context.Context, channelID int64, request service.WallVideoRepair) error {
	groupID, ok := a.cfg.ChannelMappings[channelID]
	if !ok || groupID <= 0 {
		return errors.New("requested Telegram → VK pair is not configured")
	}

	return a.migrationService.RepairWallVideo(ctx, domain.ChannelMapping{
		TelegramChannelID: channelID, VKGroupID: groupID,
	}, request)
}
