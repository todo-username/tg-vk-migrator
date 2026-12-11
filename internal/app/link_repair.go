package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
)

// RepairPublishedLink выполняет адресную правку без запуска воркеров и MTProto.
func RepairPublishedLink(ctx context.Context, cfg *config.Config, log logger.Logger, request service.LinkRepairRequest, apply bool) (string, string, bool, error) {
	groupID, ok := cfg.ChannelMappings[request.ChannelID]
	if !ok || groupID != request.GroupID || groupID <= 0 {
		return "", "", false, errors.New("requested Telegram → VK pair is not configured")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return "", "", false, errors.New("DATABASE_URL is required for PostgreSQL")
	}
	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return "", "", false, err
	}
	defer db.Close()
	client, err := newVKClient(cfg, log)
	if err != nil {
		return "", "", false, err
	}
	mapping := domain.ChannelMapping{TelegramChannelID: request.ChannelID, VKGroupID: groupID}
	return service.RepairPublishedLink(ctx, repository.NewPostRepository(db), repository.NewCommentRepository(db), client, mapping, request, apply)
}
