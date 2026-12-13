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

// Для сверки используем неизменяемый снимок авторизации без фонового refresh.
type historicalToken struct {
	vk.StaticToken
	saved *vkid.Token
}

func (t historicalToken) VKIDIdentity(access string) (int64, string) {
	return t.saved.VKIDIdentity(access)
}

func historicalCredential(cfg *config.Config, bind bool) (vk.TokenProvider, error) {
	if !cfg.UseVKID() {
		if bind || cfg.VKAccessToken == "" {
			return nil, errors.New("original VK ID authorization unavailable")
		}

		return vk.StaticToken(cfg.VKAccessToken), nil
	}

	saved, err := vkid.LoadToken(cfg.VKTokenFile)
	if err != nil || saved.AccessToken == "" || !bind && !time.Now().Before(saved.ExpiresAt) {
		return nil, errors.New("VK ID unavailable or expired; bind legacy journal before normal refresh")
	}

	return historicalToken{StaticToken: vk.StaticToken(saved.AccessToken), saved: saved}, nil
}

func ManageHistoricalCaptcha(ctx context.Context, cfg *config.Config, log logger.Logger,
	cmd service.HistoricalCaptchaCommand, complete service.CompleteBrowserCaptcha) (string, error) {
	key := service.NewDocumentJournal(filepath.Join(filepath.Dir(cfg.TelegramSessionFile), "vk-captcha.key"))
	var client *vk.Client
	if !cmd.Offline() {
		token, err := historicalCredential(cfg, cmd.Action == "bind")
		if err != nil {
			return "", err
		}

		limiter := ratelimiter.New(cfg.VKRateLimit)
		defer limiter.Stop()
		client = vk.NewClient(token, limiter, log)
	}

	if cmd.Action == "status" || cmd.Action == "bind" {
		return service.ManageHistoricalCaptcha(ctx, cfg, nil, nil, client, key, cmd, nil)
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return "", errors.New("cannot open historical VK recovery database")
	}
	defer db.Close()

	return service.ManageHistoricalCaptcha(ctx, cfg, repository.NewPostRepository(db), repository.NewCommentRepository(db),
		client, key, cmd, complete)
}
