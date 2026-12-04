package vk

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
)

func TestWallPostErrorKeepsSafeDetail(t *testing.T) {
	client := newTestClient(t, StaticToken("secret-token"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"error":{"error_code":100,"error_msg":"Wall post content is invalid: invalid attachments doc-9_22_secret-key https://host.test/?signature=secret-url","request_params":[{"key":"access_token","value":"secret-token"}]}}`)
	})

	_, err := client.CreatePost(t.Context(), 9, "", []string{"doc-9_22_secret-key"}, "guid", false)

	var gifErr *GIFRejection
	if !errors.Is(err, api.ErrParam) || errors.As(err, &gifErr) ||
		!strings.Contains(err.Error(), "wall post content is invalid") || !strings.Contains(err.Error(), "invalid attachments") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "host.test") {
		t.Fatalf("unsafe or inaccurate wall.post diagnostic: %v", err)
	}
}
