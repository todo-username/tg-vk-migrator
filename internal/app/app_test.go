package app

import (
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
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
