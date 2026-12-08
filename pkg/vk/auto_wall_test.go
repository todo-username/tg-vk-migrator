package vk

import (
	"net/http"
	"testing"
)

func TestDeleteAutoWallPostDoesNotRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reply  string
	}{
		{name: "rate limit", status: http.StatusTooManyRequests},
		{name: "redirect", status: http.StatusTemporaryRedirect},
		{name: "VK limit", status: http.StatusOK, reply: `{"error":{"error_code":6}}`},
		{name: "authentication", status: http.StatusOK, reply: `{"error":{"error_code":5}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/method/wall.delete" || r.FormValue("owner_id") != "-9" || r.FormValue("post_id") != "470" {
					t.Error("неожиданный запрос удаления")
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/method/wall.delete")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.reply))
			})

			err := client.DeleteAutoWallPostOnce(t.Context(), 9, 470)

			if err == nil || calls != 1 {
				t.Fatalf("ошибка %v, запросов %d", err, calls)
			}
		})
	}
}
