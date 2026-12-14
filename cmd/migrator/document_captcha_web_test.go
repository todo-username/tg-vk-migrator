package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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

func TestCaptchaBrowserPageJavaScript(t *testing.T) {
	chromium, err := exec.LookPath("chromium")
	if err != nil {
		t.Skip("Chromium is required to execute the CAPTCHA page")
	}

	const loader = `<script src="https://static.vk.ru/captchaSDK/loader/1/umd/index.js" defer></script>`
	for _, tc := range []struct {
		name, captchaType, showBody, want string
	}{
		{"historical success", "type_1", `return "fixture-proof";`, "callback_accepted"},
		{"historical loader", "", "", "loader_failed"},
		{"historical unsupported", "type_2", "", "widget_unsupported"},
		{"historical missing widget", "type_1", "", "classification_failed"},
		{"historical callback failure", "type_1", `return "fixture-proof";`, "callback_failed"},
		{"historical closed", "type_1", `throw "close";`, "widget_closed"},
		{"historical error", "type_1", `throw Object.assign(new Error(), {name:"private"});`, "widget_failed"},
		{"string proof", "type_1", `return "fixture-proof";`, "proof:fixture-proof"},
		{"closed widget", "type_1", `throw "close";`, "closed:1"},
		{"unknown type", "unknown", `return "fixture-proof";`, "closed:0"},
		{"missing widget", "type_1", "", "closed:0"},
		{"type 2", "type_2", `return "fixture-proof";`, "closed:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			host := "127.0.0.1:1234"
			method := ""
			if strings.HasPrefix(tc.name, "historical") {
				method = "wall.editComment"
			}
			handler := captchaBrowserHandler(ctx, host, "local-key", vk.DocumentBrowserChallenge{
				Method:      method,
				RedirectURI: "https://id.vk.ru/captcha?session_token=fixture", RemixID: "123",
				ContentType: "application/json", Until: time.Now().Add(time.Minute),
			}, make(chan captchaResult, 1))
			page := httptest.NewRecorder()
			handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "http://"+host+"/local-key", nil))
			if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), loader) {
				t.Fatal("expected rendered CAPTCHA page")
			}

			// Воспроизводим контракт SDK 1.0.11 в самой странице. Заглушка fetch
			// фиксирует результат callback, а CSP запрещает сетевые запросы.
			widget := ""
			if tc.showBody != "" {
				widget = `, captchaWidget: {show: async () => { shown++; ` + tc.showBody + ` }}`
			}
			fixture := `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'">
<output id="callback"></output><script>
let shown = 0;
const historical = ` + fmt.Sprint(method != "") + `;
let calls = 0;
console.info = (stage) => {
  if (historical && stage === "callback_accepted") document.getElementById("callback").textContent = stage;
};
console.error = (...args) => {
  if (historical) document.getElementById("callback").textContent = args.join(" ");
};
window.vkidCaptcha = Promise.resolve({checkCaptchaError: () => ({captchaType: "` + tc.captchaType + `"` + widget + `})});
if (` + fmt.Sprint(tc.captchaType == "") + `) delete window.vkidCaptcha;
window.fetch = async (path, options) => {
  const result = JSON.parse(options.body);
  if (historical && ++calls === 1) {
    if (` + fmt.Sprint(tc.name == "historical missing widget") + ` && result.unsupported) {
      document.getElementById("callback").textContent = "unexpected_unsupported";
    }
    return {ok: result.closed === true || (` + fmt.Sprint(tc.name == "historical success") + ` && result.proof === "fixture-proof")};
  }
  if (path === "/local-key/result" && options.method === "POST") {
    document.getElementById("callback").textContent = result.closed ? "closed:" + shown : "proof:" + result.proof;
  }
  return {ok: true};
};
</script>`
			dir := t.TempDir()
			path := filepath.Join(dir, "page.html")
			html := strings.Replace(page.Body.String(), loader, fixture, 1)
			if err := os.WriteFile(path, []byte(html), 0600); err != nil {
				t.Fatal(err)
			}

			output, err := exec.CommandContext(ctx, chromium, "--headless", "--disable-background-networking",
				"--disable-component-update", "--disable-sync", "--no-first-run",
				"--user-data-dir="+filepath.Join(dir, "profile"), "--dump-dom", "file://"+path).Output()
			if err != nil {
				t.Fatalf("run Chromium: %v", err)
			}
			start := `<output id="callback">`
			_, tail, _ := strings.Cut(string(output), start)
			got, _, _ := strings.Cut(tail, "</output>")
			if got != tc.want {
				t.Fatalf("callback = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRefreshDocumentChallengeRequiresExplicitRiskAcceptance(t *testing.T) {
	err := runDocumentCaptcha(t.Context(), nil, []string{"refresh-challenge"})

	if err == nil || !strings.Contains(err.Error(), "requires --accept-duplicate-risk") {
		t.Fatalf("missing opt-in was not rejected: %v", err)
	}
}

func TestHistoricalCaptchaCommandRejectsMissingOperation(t *testing.T) {
	err := runCommand(t.Context(), nil, "vk-historical-captcha", []string{"resume-web"})

	if err == nil || !strings.Contains(err.Error(), "--operation") {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestHistoricalCaptchaPage(t *testing.T) {
	for _, method := range []string{"wall.edit", "wall.editComment", "image"} {
		t.Run(method, func(t *testing.T) {
			challenge := vk.DocumentBrowserChallenge{Method: method, Until: time.Now().Add(time.Minute)}
			if method == "image" {
				challenge.Method = "wall.edit"
				challenge.Image = "https://vk.com/captcha.php?fixture"
			}
			handler := captchaBrowserHandler(t.Context(), "localhost", "key", challenge, make(chan captchaResult, 1))
			page := httptest.NewRecorder()

			handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "http://localhost/key", nil))

			body := page.Body.String()
			if method == "image" {
				if !strings.Contains(body, challenge.Image) || strings.Contains(body, "captchaSDK") {
					t.Fatal("invalid image challenge")
				}
			} else if !strings.Contains(body, `url: "https://api.vk.com/method/`+method+`"`) || strings.Contains(body, "docs.save") {
				t.Fatal("wrong widget method")
			}
		})
	}
}

func TestHistoricalCaptchaRequiresAdminConfirmation(t *testing.T) {
	for _, action := range []string{"quarantine", "release", "restore", "renew"} {
		t.Run(action, func(t *testing.T) {
			args := []string{action, "--operation", "fixture"}

			err := runCommand(t.Context(), nil, "vk-historical-captcha", args)

			if err == nil || !strings.Contains(err.Error(), "--confirm") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestCaptchaBrowserPostsProofToLoopback(t *testing.T) {
	chromium, err := exec.LookPath("chromium")
	if err != nil {
		t.Skip("Chromium is required to send the browser callback")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	result := make(chan captchaResult, 1)
	referrer := make(chan string, 1)
	challenge := vk.DocumentBrowserChallenge{Method: "wall.editComment", Until: time.Now().Add(time.Minute)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler := captchaBrowserHandler(ctx, r.Host, "local-key", challenge, result)
		if r.Method == http.MethodPost {
			referrer <- r.Referer()
			handler.ServeHTTP(w, r)

			return
		}

		// Подменяем только SDK, чтобы настоящий браузер отправил POST без обращения к VK.
		page := httptest.NewRecorder()
		handler.ServeHTTP(page, r)
		for name, values := range page.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(page.Code)
		const loader = `<script src="https://static.vk.ru/captchaSDK/loader/1/umd/index.js" defer></script>`
		const sdk = `<script nonce="local-key">
window.vkidCaptcha = Promise.resolve({checkCaptchaError: () => ({
  captchaType: "type_1", captchaWidget: {show: async () => "fixture-proof"}
})});
</script>`
		fmt.Fprint(w, strings.Replace(page.Body.String(), loader, sdk, 1))
	}))
	defer server.Close()

	profile := t.TempDir()
	cmd := exec.CommandContext(ctx, chromium, "--headless", "--disable-background-networking",
		"--disable-component-update", "--disable-sync", "--no-first-run",
		"--user-data-dir="+profile, server.URL+"/local-key")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()

		// Дочерние процессы Chromium могут завершить последнюю запись после выхода основного процесса.
		for attempt := 0; ; attempt++ {
			err := os.RemoveAll(profile)
			if err == nil {
				return
			}
			if !errors.Is(err, syscall.ENOTEMPTY) || attempt == 20 {
				t.Errorf("не удалось удалить временный профиль Chromium: %v", err)

				return
			}

			time.Sleep(25 * time.Millisecond)
		}
	}()

	select {
	case got := <-result:
		if got.Proof != "fixture-proof" || got.Closed || <-referrer != "" {
			t.Fatal("callback failed to send proof without Referer")
		}
	case <-ctx.Done():
		t.Fatal("browser callback did not reach the handler")
	}
}
