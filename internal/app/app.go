package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/session"
	_ "github.com/jackc/pgx/v5/stdlib" // Регистрирует драйвер pgx для database/sql.

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

type App struct {
	cfg              *config.Config
	log              logger.Logger
	db               *sql.DB
	migrationService *service.MigrationService
	tgClient         *telegram.Client
	vkClient         *vk.Client
	wg               sync.WaitGroup
	cancelWorkers    context.CancelFunc
}

func New(cfg *config.Config, log logger.Logger) (_ *App, err error) {
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return nil, errors.New("DATABASE_URL is required for PostgreSQL")
	}

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	defer func() {
		if err != nil {
			db.Close()
		}
	}()

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	if err := repository.RunMigrations(db); err != nil {
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	postRepo := repository.NewPostRepository(db)
	mediaRepo := repository.NewMediaRepository(db)
	commentRepo := repository.NewCommentRepository(db)

	vkClient, err := newVKClient(cfg, log)
	if err != nil {
		return nil, err
	}

	// Пользовательская сессия MTProto (создаётся утилитой create_session)
	if err := telegram.CheckSessionFile(cfg.TelegramSessionFile); err != nil {
		return nil, err
	}

	sessionStorage := &session.FileStorage{Path: cfg.TelegramSessionFile}

	tgRateLimiter := ratelimiter.New(cfg.TelegramRateLimit)
	tgClient, err := telegram.NewClient(
		sessionStorage,
		cfg.TelegramAPIID,
		cfg.TelegramAPIHash,
		tgRateLimiter,
		log,
	)

	if err != nil {
		return nil, fmt.Errorf("failed to create telegram client: %w", err)
	}

	migrationService := service.NewMigrationService(
		tgClient,
		vkClient,
		postRepo,
		mediaRepo,
		commentRepo,
		repository.NewStoryRepository(db),
		repository.NewAvatarRepository(db),
		cfg,
		log,
	)

	migrationService.SetDocumentJournal(service.NewDocumentJournal(filepath.Join(filepath.Dir(cfg.TelegramSessionFile), "vk-captcha.key")))

	return &App{
		cfg:              cfg,
		log:              log,
		db:               db,
		migrationService: migrationService,
		tgClient:         tgClient,
		vkClient:         vkClient,
	}, nil
}

func newVKClient(cfg *config.Config, log logger.Logger) (*vk.Client, error) {
	vkRateLimiter := ratelimiter.New(cfg.VKRateLimit)

	var vkTokens vk.TokenProvider
	if cfg.UseVKID() {
		ts, err := vkid.NewTokenSource(cfg.VKTokenFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load VK ID token: %w", err)
		}

		log.Info("Using VK ID token", "file", cfg.VKTokenFile, "vk_user_id", ts.UserID())
		vkTokens = ts
	} else {
		log.Info("Using static VK_ACCESS_TOKEN")

		vkTokens = vk.StaticToken(cfg.VKAccessToken)
	}

	return vk.NewClient(vkTokens, vkRateLimiter, log), nil
}

func (a *App) BackfillComments(ctx context.Context, channelID int64, messageID int, force bool) error {
	return a.migrationService.BackfillComments(ctx, channelID, messageID, force)
}

func (a *App) MigrateStory(ctx context.Context, channelID int64, storyID int) (int64, error) {
	groupID, ok := a.cfg.ChannelMappings[channelID]
	if !ok {
		return 0, fmt.Errorf("Telegram channel %d has no VK group mapping", channelID)
	}

	return a.migrationService.MigrateStory(ctx, domain.ChannelMapping{TelegramChannelID: channelID, VKGroupID: groupID}, storyID)
}

func (a *App) Start(ctx context.Context) error {
	a.log.Info("Starting migration service",
		"channels", len(a.cfg.ChannelMappings))

	initCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if err := a.tgClient.WaitReady(initCtx); err != nil {
		return fmt.Errorf("telegram: %w", err)
	}

	for tgChannelID, vkGroupID := range a.cfg.ChannelMappings {
		if _, err := a.tgClient.ResolveChannel(initCtx, tgChannelID); err != nil {
			return fmt.Errorf("telegram: %w", err)
		}

		if err := a.vkClient.GetGroupInfo(initCtx, vkGroupID); err != nil {
			return fmt.Errorf("vk group %d: %w", vkGroupID, err)
		}

		// Проверяем права заранее: иначе каждый пост будет тратить попытки на ошибку авторизации.
		if err := a.vkClient.CheckWallUpload(initCtx, vkGroupID); err != nil {
			return fmt.Errorf("vk group %d: %w", vkGroupID, err)
		}
	}

	n, err := repository.NewPostRepository(a.db).ResetProcessing(ctx)
	if err != nil {
		return fmt.Errorf("failed to reset processing posts: %w", err)
	}

	if n > 0 {
		a.log.Warn("Posts stuck in processing were returned to the queue", "count", n)
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	a.cancelWorkers = cancelWorkers

	for channelID, groupID := range a.cfg.ChannelMappings {
		mapping := domain.ChannelMapping{TelegramChannelID: channelID, VKGroupID: groupID}

		a.startWorker(workerCtx, 10*time.Second, func() error {
			return a.migrationService.MigrateChannel(workerCtx, mapping)
		}, func(err error) {
			a.log.Error("Migration failed", "telegram_channel_id", channelID, "error", err)
		})

		a.startWorker(workerCtx, 10*time.Second, func() error {
			return a.migrationService.SyncComments(workerCtx, mapping)
		}, func(err error) {
			a.log.Warn("Failed to synchronize comments", "telegram_channel_id", channelID, "error", err)
		})

		a.startWorker(workerCtx, 30*time.Second, func() error {
			return a.migrationService.SyncStories(workerCtx, mapping)
		}, func(err error) {
			a.log.Warn("Failed to synchronize stories", "telegram_channel_id", channelID, "error", err)
		})

		a.startWorker(workerCtx, 30*time.Second, func() error {
			return a.migrationService.SyncPostLinks(workerCtx, mapping)
		}, func(err error) {
			a.log.Warn("Failed to synchronize post links", "telegram_channel_id", channelID, "vk_group_id", groupID, "error", err)
		})

		a.startWorker(workerCtx, 30*time.Second, func() error {
			return a.migrationService.SyncAutoWall(workerCtx, mapping)
		}, func(err error) {
			a.log.Warn("Failed to reconcile VK auto wall posts", "vk_group_id", groupID, "error", err)
		})

		a.log.Info("Started workers for channel", "telegram_channel_id", channelID, "vk_group_id", groupID)
	}

	a.startWorker(workerCtx, 5*time.Minute, func() error {
		return a.migrationService.SyncAvatars(workerCtx)
	}, func(err error) {
		a.log.Warn("Failed to synchronize avatars", "error", err)
	})

	return nil
}

func (a *App) startWorker(ctx context.Context, interval time.Duration, run func() error, report func(error)) {
	a.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var blocked string
		for ctx.Err() == nil {
			if err := run(); err != nil && ctx.Err() == nil {
				if errors.Is(err, vk.ErrCaptchaRequired) || errors.Is(err, repository.ErrVKUploadPending) {
					if blocked != err.Error() {
						blocked = err.Error()
						a.log.Info("VK operation awaiting reconciliation or CAPTCHA", "reason", blocked)
					}
				} else {
					blocked = ""
					report(err)
				}
			} else {
				blocked = ""
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (a *App) Shutdown(ctx context.Context) {
	a.log.Info("Shutting down application...")

	if a.cancelWorkers != nil {
		a.cancelWorkers()
	}

	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		a.log.Info("All workers stopped")
	case <-ctx.Done():
		a.log.Warn("Shutdown timeout exceeded")
	}

}

func (a *App) Close() error {
	if a.tgClient != nil {
		a.tgClient.Close()
	}

	if a.db != nil {
		return a.db.Close()
	}

	return nil
}
