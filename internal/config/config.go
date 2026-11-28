package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/joho/godotenv"
)

type Config struct {
	TelegramSessionFile string
	TelegramAPIID       int
	TelegramAPIHash     string
	VKAccessToken       string
	VKTokenFile         string // токен VK ID (создаётся ./vk_auth); имеет приоритет над VKAccessToken
	DatabaseURL         string

	// Маппинг каналов: Telegram channel ID -> VK group ID
	ChannelMappings map[int64]int64
	ExistingPosts   []ExistingPost
	VKChatMappings  map[int64]int64 // подписанный ID чата Telegram -> chat_id VK

	// Настройки rate limiting
	TelegramRateLimit int // запросов в секунду
	VKRateLimit       int // запросов в секунду

	// Настройки обработки
	BatchSize         int
	RetryMaxAttempts  int
	RetryInitialDelay int // секунды
	MaxFileSizeMB     int // файлы крупнее не скачиваются из Telegram

}

// ExistingPost links a manually published Telegram post and VK wall post.
type ExistingPost struct {
	TelegramChannelID int64 `json:"telegram_channel_id"`
	TelegramMessageID int   `json:"telegram_message_id"`
	VKGroupID         int64 `json:"vk_group_id"`
	VKPostID          int64 `json:"vk_post_id"`
}

func Load() (*Config, error) {
	// Загружаем .env файл если он существует
	_ = godotenv.Load()

	cfg := &Config{
		TelegramSessionFile: os.Getenv("TELEGRAM_SESSION_FILE"),
		TelegramAPIID:       getEnvAsInt("TELEGRAM_API_ID", 0),
		TelegramAPIHash:     os.Getenv("TELEGRAM_API_HASH"),
		VKAccessToken:       os.Getenv("VK_ACCESS_TOKEN"),
		VKTokenFile:         getEnvOrDefault("VK_TOKEN_FILE", "session/vk_token.json"),
		DatabaseURL:         getEnvOrDefault("DATABASE_URL", "postgres://migrator:migrator@localhost:5432/migrator?sslmode=disable"),
		TelegramRateLimit:   getEnvAsInt("TELEGRAM_RATE_LIMIT", 25),
		VKRateLimit:         getEnvAsInt("VK_RATE_LIMIT", 3),
		BatchSize:           getEnvAsInt("BATCH_SIZE", 100),
		RetryMaxAttempts:    getEnvAsInt("RETRY_MAX_ATTEMPTS", 5),
		RetryInitialDelay:   getEnvAsInt("RETRY_INITIAL_DELAY", 1),
		MaxFileSizeMB:       getEnvAsInt("MAX_FILE_SIZE_MB", 512),
	}

	if cfg.TelegramAPIID == 0 || cfg.TelegramAPIHash == "" {
		return nil, errors.New("TELEGRAM_API_ID and TELEGRAM_API_HASH are required")
	}

	if cfg.TelegramSessionFile == "" {
		return nil, errors.New("TELEGRAM_SESSION_FILE is required")
	}

	if cfg.VKAccessToken == "" && !cfg.UseVKID() {
		return nil, errors.New("VK token is required: run ./vk_auth (VK ID) or set VK_ACCESS_TOKEN")
	}

	// Парсим маппинг каналов из JSON
	mappingsJSON := os.Getenv("CHANNEL_MAPPINGS")
	if mappingsJSON == "" {
		return nil, errors.New("CHANNEL_MAPPINGS is required")
	}

	if err := json.Unmarshal([]byte(mappingsJSON), &cfg.ChannelMappings); err != nil {
		return nil, fmt.Errorf("failed to parse CHANNEL_MAPPINGS: %w", err)
	}

	if len(cfg.ChannelMappings) == 0 {
		return nil, errors.New("CHANNEL_MAPPINGS must contain at least one mapping")
	}

	for tgID, vkID := range cfg.ChannelMappings {
		if tgID == 0 {
			return nil, errors.New("CHANNEL_MAPPINGS: telegram channel id must not be 0")
		}
		if vkID <= 0 {
			return nil, fmt.Errorf("CHANNEL_MAPPINGS: VK group id for channel %d must be a positive number (without minus)", tgID)
		}
	}

	existingPosts, err := parseExistingPosts(os.Getenv("EXISTING_POST_MAPPINGS"))
	if err != nil {
		return nil, err
	}
	cfg.ExistingPosts = existingPosts

	chatMappings, err := parseChatMappings(os.Getenv("VK_CHAT_MAPPINGS"))
	if err != nil {
		return nil, err
	}
	cfg.VKChatMappings = chatMappings

	if cfg.TelegramRateLimit <= 0 || cfg.VKRateLimit <= 0 {
		return nil, errors.New("TELEGRAM_RATE_LIMIT and VK_RATE_LIMIT must be positive")
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.RetryMaxAttempts <= 0 {
		cfg.RetryMaxAttempts = 1
	}

	return cfg, nil
}

func parseExistingPosts(value string) ([]ExistingPost, error) {
	if value == "" {
		return nil, nil
	}
	var posts []ExistingPost
	if err := json.Unmarshal([]byte(value), &posts); err != nil {
		return nil, fmt.Errorf("parse EXISTING_POST_MAPPINGS: %w", err)
	}
	sources := make(map[[3]int64]bool, len(posts))
	targets := make(map[[2]int64]bool, len(posts))
	for _, post := range posts {
		if post.TelegramChannelID == 0 || post.TelegramMessageID <= 0 || post.VKGroupID <= 0 || post.VKPostID <= 0 {
			return nil, errors.New("EXISTING_POST_MAPPINGS: invalid Telegram or VK ID")
		}
		source := [3]int64{post.TelegramChannelID, post.VKGroupID, int64(post.TelegramMessageID)}
		target := [2]int64{post.VKGroupID, post.VKPostID}
		if sources[source] || targets[target] {
			return nil, errors.New("EXISTING_POST_MAPPINGS: duplicate source or VK wall post")
		}
		sources[source], targets[target] = true, true
	}
	return posts, nil
}

func parseChatMappings(value string) (map[int64]int64, error) {
	if value == "" {
		return nil, nil
	}
	var mappings map[int64]int64
	if err := json.Unmarshal([]byte(value), &mappings); err != nil {
		return nil, fmt.Errorf("failed to parse VK_CHAT_MAPPINGS: %w", err)
	}
	const peerOffset = 2_000_000_000
	targets := make(map[int64]bool, len(mappings))
	for telegramID, vkID := range mappings {
		if vkID >= peerOffset {
			vkID -= peerOffset
		}
		if telegramID >= 0 || vkID <= 0 || vkID >= peerOffset {
			return nil, errors.New("VK_CHAT_MAPPINGS: expected a negative Telegram chat ID and a positive VK chat ID")
		}
		if targets[vkID] {
			return nil, fmt.Errorf("VK_CHAT_MAPPINGS: VK chat %d is mapped more than once", vkID)
		}
		targets[vkID] = true
		mappings[telegramID] = vkID
	}
	return mappings, nil
}

// UseVKID сообщает, есть ли файл токена VK ID (тогда он используется вместо VK_ACCESS_TOKEN).
func (c *Config) UseVKID() bool {
	info, err := os.Stat(c.VKTokenFile)
	return err == nil && !info.IsDir()
}

// MaxFileSizeBytes возвращает лимит размера файла в байтах (0 — без лимита).
func (c *Config) MaxFileSizeBytes() int64 {
	if c.MaxFileSizeMB <= 0 {
		return 0
	}
	return int64(c.MaxFileSizeMB) * 1024 * 1024
}

func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvAsInt(key string, defaultValue int) int {
	value, err := strconv.Atoi(os.Getenv(key))
	if err != nil {
		return defaultValue
	}
	return value
}
