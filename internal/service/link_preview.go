package service

import (
	"net/url"
	"strings"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

func singlePreviewURL(group []telegram.Message) string {
	var preview string
	for _, message := range group {
		if message.PreviewURL == "" {
			continue
		}
		if preview != "" && preview != message.PreviewURL {
			return ""
		}
		preview = message.PreviewURL
	}
	return preview
}

func validWallPreviewURL(raw string) bool {
	// VK serializes the whole attachment list as one comma-separated value.
	if strings.ContainsAny(raw, ", \t\r\n") {
		return false
	}
	link, err := url.Parse(raw)
	return err == nil && (link.Scheme == "https" || link.Scheme == "http") && link.Hostname() != "" && link.User == nil
}
