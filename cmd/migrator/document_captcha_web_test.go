package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestCaptchaBrowserCallback(t *testing.T) {
	const host = "127.0.0.1:1234"
	const origin = "http://" + host
	const bigID = "18446744073709551615"

	for _, closed := range []bool{false, true} {
		result := make(chan captchaResult, 1)
		handler := captchaBrowserHandler(t.Context(), host, "local-key", vk.DocumentBrowserChallenge{
			RedirectURI: "https://id.vk.ru/captcha?session_token=fixture", RemixID: bigID,
			ContentType: "application/json", Until: time.Now().Add(time.Minute),
		}, result)
		request := func(method, path, source, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
			r.Header.Set("Origin", source)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			return w
		}

		page := request(http.MethodGet, "/local-key", "", "")
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `remixstlid: "`+bigID+`"`) ||
			!strings.Contains(page.Body.String(), "https://static.vk.ru/captchaSDK/loader/1/umd/index.js") ||
			strings.Contains(page.Body.String(), "access_token") || page.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("unexpected browser document")
		}

		body := `{"proof":"fixture"}`
		if closed {
			body = `{"closed":true}`
		}
		if request(http.MethodPost, "/wrong/result", origin, body).Code != http.StatusNotFound ||
			request(http.MethodPost, "/local-key/result", "https://other.invalid", body).Code != http.StatusForbidden ||
			request(http.MethodPost, "/local-key/result", origin, "{}").Code != http.StatusBadRequest || len(result) != 0 {
			t.Fatal("unauthorized or invalid result was accepted")
		}
		if request(http.MethodPost, "/local-key/result", origin, body).Code != http.StatusNoContent ||
			request(http.MethodPost, "/local-key/result", origin, body).Code != http.StatusConflict || len(result) != 1 {
			t.Fatal("callback was not consumed exactly once")
		}

		got := <-result
		if got.Closed != closed || (!closed && got.Proof != "fixture") || (closed && got.Proof != "") {
			t.Fatal("closure and successful completion were confused")
		}
	}
}
