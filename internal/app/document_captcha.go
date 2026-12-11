package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

func ManageDocumentCaptcha(ctx context.Context, cfg *config.Config, log logger.Logger,
	target service.DocumentCaptchaTarget, action, answer string, complete service.CompleteBrowserCaptcha) (string, error) {
	group, ok := cfg.ChannelMappings[target.Channel]
	if !ok || group != target.Group || group <= 0 {
		return "", errors.New("requested Telegram → VK pair is not configured")
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return "", err
	}
	defer db.Close()

	var client *vk.Client
	if action == "resume" || action == "resume-web" || action == "refresh-challenge" {
		token := cfg.VKAccessToken
		if cfg.UseVKID() {
			saved, err := vkid.LoadToken(cfg.VKTokenFile)
			if err != nil || !time.Now().Before(saved.ExpiresAt) {
				return "", errors.New("saved VK ID token is unavailable or expired; document recovery does not refresh it")
			}

			token = saved.AccessToken
		}

		limiter := ratelimiter.New(cfg.VKRateLimit)
		defer limiter.Stop()
		client = vk.NewClient(vk.StaticToken(token), limiter, log)
	}

	journal := service.NewDocumentJournal(filepath.Join(filepath.Dir(cfg.TelegramSessionFile), "vk-captcha.key"))

	return service.ManageDocumentCaptcha(ctx, repository.NewPostRepository(db), repository.NewCommentRepository(db),
		client, journal, target, action, answer, complete)
}
