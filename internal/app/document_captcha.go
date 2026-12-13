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
		token, err := captchaToken(cfg)
		if err != nil {
			return "", err
		}

		limiter := ratelimiter.New(cfg.VKRateLimit)
		defer limiter.Stop()
		client = vk.NewClient(vk.StaticToken(token), limiter, log)
	}

	journal := service.NewDocumentJournal(filepath.Join(filepath.Dir(cfg.TelegramSessionFile), "vk-captcha.key"))

	return service.ManageDocumentCaptcha(ctx, repository.NewPostRepository(db), repository.NewCommentRepository(db),
		client, journal, target, action, answer, complete)
}

func captchaToken(cfg *config.Config) (string, error) {
	token := cfg.VKAccessToken
	if cfg.UseVKID() {
		saved, err := vkid.LoadToken(cfg.VKTokenFile)
		if err != nil || !time.Now().Before(saved.ExpiresAt) {
			return "", errors.New("saved VK ID token is unavailable or expired; CAPTCHA recovery does not refresh it")
		}

		token = saved.AccessToken
	}

	return token, nil
}

func ManageHistoricalCaptcha(ctx context.Context, cfg *config.Config, log logger.Logger,
	action, operation string, complete service.CompleteBrowserCaptcha) (string, error) {
	key := service.NewDocumentJournal(filepath.Join(filepath.Dir(cfg.TelegramSessionFile), "vk-captcha.key"))
	if action == "status" {
		return service.ManageHistoricalCaptcha(ctx, cfg, nil, nil, nil, key, action, operation, nil)
	}

	token, err := captchaToken(cfg)
	if err != nil {
		return "", err
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return "", errors.New("cannot open historical VK recovery database")
	}
	defer db.Close()

	limiter := ratelimiter.New(cfg.VKRateLimit)
	defer limiter.Stop()
	client := vk.NewClient(vk.StaticToken(token), limiter, log)

	return service.ManageHistoricalCaptcha(ctx, cfg, repository.NewPostRepository(db), repository.NewCommentRepository(db),
		client, key, action, operation, complete)
}
