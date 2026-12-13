package config

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func isolateLoadEnvironment(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	for key, value := range map[string]string{
		"TELEGRAM_API_ID":        "12345",
		"TELEGRAM_API_HASH":      "test_hash",
		"TELEGRAM_SESSION_FILE":  "session.json",
		"VK_ACCESS_TOKEN":        "test_vk_token",
		"VK_TOKEN_FILE":          "missing-token.json",
		"DATABASE_URL":           "postgres://fixture@localhost/fixture",
		"CHANNEL_MAPPINGS":       `{"-1001234567890": 123456789}`,
		"EXISTING_POST_MAPPINGS": "",
		"VK_CHAT_MAPPINGS":       "",
		"TELEGRAM_RATE_LIMIT":    "",
		"VK_RATE_LIMIT":          "",
		"VK_AUTO_WALL_CLEANUP":   "",
		"BATCH_SIZE":             "",
		"RETRY_MAX_ATTEMPTS":     "",
		"RETRY_INITIAL_DELAY":    "",
		"MAX_FILE_SIZE_MB":       "",
	} {
		t.Setenv(key, value)
	}
}

func TestLoad_MissingTelegramAPIID(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("TELEGRAM_API_ID", "")

	_, err := Load()

	if err == nil || !strings.Contains(err.Error(), "TELEGRAM_API_ID and TELEGRAM_API_HASH are required") {
		t.Fatalf("ожидалась ошибка об отсутствии реквизитов Telegram, получено %v", err)
	}
}

func TestLoad_MissingTelegramSessionFile(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("TELEGRAM_SESSION_FILE", "")

	_, err := Load()

	if err == nil || !strings.Contains(err.Error(), "TELEGRAM_SESSION_FILE") {
		t.Fatalf("ожидалась ошибка об отсутствии файла сессии, получено %v", err)
	}
}

func TestLoad_MissingVKToken(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("VK_ACCESS_TOKEN", "")

	_, err := Load()

	if err == nil || !strings.Contains(err.Error(), "VK token is required") {
		t.Fatalf("ожидалась ошибка об отсутствии токена VK, получено %v", err)
	}
}

func TestLoad_InvalidChannelMappings(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("CHANNEL_MAPPINGS", "invalid json")

	_, err := Load()

	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) || !strings.Contains(err.Error(), "CHANNEL_MAPPINGS") {
		t.Fatalf("ожидалась синтаксическая ошибка CHANNEL_MAPPINGS, получено %v", err)
	}
}

func TestLoad_EmptyChannelMappings(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("CHANNEL_MAPPINGS", "{}")

	_, err := Load()

	if err == nil || !strings.Contains(err.Error(), "CHANNEL_MAPPINGS must contain at least one mapping") {
		t.Fatalf("ожидалась ошибка о пустых сопоставлениях каналов, получено %v", err)
	}
}

func TestGetEnvOrDefault(t *testing.T) {
	t.Setenv("NON_EXISTENT_KEY", "")
	if err := os.Unsetenv("NON_EXISTENT_KEY"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_KEY", "test_value")

	missing := getEnvOrDefault("NON_EXISTENT_KEY", "default_value")
	present := getEnvOrDefault("TEST_KEY", "default_value")

	if missing != "default_value" || present != "test_value" {
		t.Fatalf("значения для отсутствующей и заданной переменных: %q, %q", missing, present)
	}
}

func TestGetEnvAsInt(t *testing.T) {
	t.Setenv("NON_EXISTENT_KEY", "")
	if err := os.Unsetenv("NON_EXISTENT_KEY"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_INT", "100")
	t.Setenv("TEST_INVALID_INT", "not_a_number")

	missing := getEnvAsInt("NON_EXISTENT_KEY", 42)
	present := getEnvAsInt("TEST_INT", 42)
	invalid := getEnvAsInt("TEST_INVALID_INT", 42)

	if missing != 42 || present != 100 || invalid != 42 {
		t.Fatalf("значения для отсутствующей, заданной и некорректной переменных: %d, %d, %d", missing, present, invalid)
	}
}

func TestLoadDatabaseURL(t *testing.T) {
	const dsn = "postgres://fixture:p%40ss@db.example.test:6543/fixture?sslmode=verify-full"
	for _, tc := range []struct {
		name, value string
		unset       bool
	}{
		{name: "absent", unset: true},
		{name: "empty"},
		{name: "whitespace", value: " \t\n"},
		{name: "configured", value: dsn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLoadEnvironment(t)
			t.Setenv("DATABASE_URL", tc.value)
			if tc.unset {
				if err := os.Unsetenv("DATABASE_URL"); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := Load()

			if err != nil {
				t.Fatalf("загрузка конфигурации: %v", err)
			}
			if cfg.DatabaseURL != tc.value {
				t.Fatal("DATABASE_URL в конфигурации отличается от значения окружения")
			}
		})
	}
}

func TestLoadAutoWallCleanupRequiresOptIn(t *testing.T) {
	isolateLoadEnvironment(t)
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", false}, {"false", false}, {"invalid", false}, {"true", true}} {
		t.Setenv("VK_AUTO_WALL_CLEANUP", tc.value)

		cfg, err := Load()

		if err != nil || cfg.VKAutoWallCleanup != tc.want {
			t.Fatalf("VK_AUTO_WALL_CLEANUP=%q: конфигурация %v, ошибка %v", tc.value, err == nil, err)
		}
	}
}

func TestHistoricalCaptchaOfflineWithoutVKToken(t *testing.T) {
	isolateLoadEnvironment(t)
	t.Setenv("VK_ACCESS_TOKEN", "")

	cfg, err := LoadHistoricalJournal()
	_, normalErr := Load()

	if err != nil || len(cfg.ChannelMappings) != 1 || normalErr == nil {
		t.Fatal("only offline journal administration may load without VK credentials")
	}
}

func TestLoadCommentMode(t *testing.T) {
	isolateLoadEnvironment(t)
	for _, tc := range []struct {
		name, value, want string
	}{
		{"absent", "", "none"},
		{"empty", "", "none"},
		{"none", "none", "none"},
		{"discussion", "discussion", "discussion"},
		{"all", "all", "all"},
		{"invalid", "users", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_COMMENT_MODE", tc.value)
			if tc.name == "absent" {
				if err := os.Unsetenv("TG_COMMENT_MODE"); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := Load()

			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "TG_COMMENT_MODE") {
					t.Fatalf("ожидалась ошибка режима, получено %v", err)
				}

				return
			}

			if err != nil || string(cfg.CommentMode) != tc.want {
				t.Fatalf("конфигурация %v, ошибка %v, ожидался режим %s", cfg, err, tc.want)
			}
		})
	}
}
