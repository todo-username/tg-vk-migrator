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

func TestVerifyAutoWallVideo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   string
		wantErr bool
	}{
		{
			name:  "available clip",
			reply: `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video"}]}}`,
		},
		{
			name:    "processing clip",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video","processing":1}]}}`,
			wantErr: false,
		},
		{
			name:    "restricted clip",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video","can_play":0}]}}`,
			wantErr: true,
		},
		{
			name:    "deleted clip",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video","restriction":{"can_play":0}}]}}`,
			wantErr: true,
		},
		{
			name:    "missing clip",
			reply:   `{"response":{"items":[]}}`,
			wantErr: true,
		},
		{
			name:    "wrong video",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":480,"type":"short_video"}]}}`,
			wantErr: true,
		},
		{
			name:    "processing restricted clip",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video","processing":1,"can_play":0}]}}`,
			wantErr: true,
		},
		{
			name:    "unknown processing state",
			reply:   `{"response":{"items":[{"owner_id":-9,"id":479,"type":"short_video","processing":2}]}}`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.reply))
			})

			err := client.VerifyAutoWallVideo(t.Context(), 9, 479, "-9_479")

			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
