package app

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

func TestNewRequiresDatabaseURL(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGPORT", "invalid-test-port")
	for _, tc := range []struct {
		name, url string
	}{
		{"empty", ""},
		{"whitespace", " \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{DatabaseURL: tc.url}

			app, err := New(cfg, nil)

			if app != nil || err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") {
				t.Fatalf("ожидалась ошибка об отсутствии DATABASE_URL, получено %v", err)
			}
		})
	}
}

func TestHistoricalCaptchaExpiredCredential(t *testing.T) {
	cfg := &config.Config{VKTokenFile: filepath.Join(t.TempDir(), "fixture.json"), VKAccessToken: "wrong"}
	saved := &vkid.Token{ClientID: "app", DeviceID: "device", UserID: 42, RefreshToken: "fixture-refresh",
		AccessToken: "fixture", ExpiresAt: time.Now().Add(-time.Hour)}
	if err := vkid.SaveToken(cfg.VKTokenFile, saved); err != nil {
		t.Fatal(err)
	}

	_, expired := historicalCredential(cfg, false)
	offline, bindErr := historicalCredential(cfg, true)
	_, docsErr := captchaToken(cfg)

	if expired == nil || docsErr == nil || bindErr != nil || offline == nil {
		t.Fatal("expired VK ID must only be available for offline binding")
	}
}

func TestHistoricalCaptchaLegacyBinding(t *testing.T) {
	cfg := &config.Config{VKTokenFile: filepath.Join(t.TempDir(), "fixture.json")}
	saved := &vkid.Token{ClientID: "app", DeviceID: "device", UserID: 42, RefreshToken: "fixture-refresh",
		AccessToken: "fixture", ExpiresAt: time.Now().Add(-time.Hour)}
	if err := vkid.SaveToken(cfg.VKTokenFile, saved); err != nil {
		t.Fatal(err)
	}
	offline, err := historicalCredential(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	limiter := ratelimiter.New(100)
	defer limiter.Stop()
	client := vk.NewClient(offline, limiter, nil)
	state := vk.WallEditState{TokenHash: fmt.Sprintf("%x", sha256.Sum256([]byte("fixture")))}
	other := vk.WallEditState{TokenHash: "different"}

	bound := client.BindWallCredential(t.Context(), &state)
	wrong := client.BindWallCredential(t.Context(), &other)
	rebound := client.BindWallCredential(t.Context(), &state)

	if bound != nil || wrong == nil || rebound == nil || state.UserID != 42 || state.Application == "" || other.UserID != 0 {
		t.Fatal("unsafe offline binding")
	}
}
