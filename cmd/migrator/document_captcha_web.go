package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/telegram-vk-migrator/pkg/vk"
)

var errBrowserCaptchaClosed = errors.New("VK browser CAPTCHA closed without confirmation")

type captchaResult struct {
	Proof       string `json:"proof"`
	Closed      bool   `json:"closed"`
	Unsupported bool   `json:"unsupported"`
}

func runBrowserCaptcha(ctx context.Context, challenge vk.DocumentBrowserChallenge) (string, error) {
	ctx, cancel := context.WithDeadline(ctx, challenge.Until)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("could not start local CAPTCHA server")
	}
	host := listener.Addr().String()
	var random [32]byte
	rand.Read(random[:])
	key := hex.EncodeToString(random[:])
	result := make(chan captchaResult, 1)
	server := &http.Server{Handler: captchaBrowserHandler(ctx, host, key, challenge, result),
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second,
		MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	defer server.Close()
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()

	if challenge.Method != "" {
		fmt.Printf("Срок локальной проверки VK до %s. При ошибке сохраните только коды этапов из консоли браузера.\n", challenge.Until.Format(time.RFC3339))
	}

	fmt.Printf("Откройте в браузере на этой машине: http://%s/%s\n", host, key)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-stopped:
		return "", errors.New("local CAPTCHA server stopped")
	case reply := <-result:
		// В ответе браузера нет подтверждения, если виджет просто закрыт.
		if reply.Unsupported && challenge.Method != "" {
			return "", vk.ErrWallCaptchaUnsupported
		}

		if reply.Closed {
			return "", errBrowserCaptchaClosed
		}

		return reply.Proof, ctx.Err()
	}
}

func captchaBrowserHandler(ctx context.Context, host, key string, challenge vk.DocumentBrowserChallenge,
	result chan<- captchaResult) http.Handler {
	base := "/" + key
	origin := "http://" + host
	var used atomic.Bool

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Host != host || ctx.Err() != nil || !time.Now().Before(challenge.Until) {
			http.NotFound(w, r)
			return
		}

		switch {
		case r.URL.Path == base && r.Method == http.MethodGet && !used.Load():
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			images := "data: https://*.vk.ru https://*.vk.com"
			if challenge.Image != "" {
				images += " https://vk.ru https://vk.com https://*.userapi.com https://*.vkuserphoto.ru"
			}

			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+key+
				"' https://static.vk.ru; connect-src 'self' https://*.vk.ru https://*.vk.com; "+
				"frame-src https://*.vk.ru https://*.vk.com; img-src "+images+"; "+
				"style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			_ = captchaBrowserPage.Execute(w, struct {
				Key, Callback string
				Challenge     vk.DocumentBrowserChallenge
			}{key, base + "/result", challenge})
		case r.URL.Path == base+"/result" && r.Method == http.MethodPost:
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if r.Header.Get("Origin") != origin || mediaType != "application/json" {
				w.WriteHeader(http.StatusForbidden)
				return
			}

			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
			decoder.DisallowUnknownFields()
			var reply captchaResult
			if err := decoder.Decode(&reply); err != nil || decoder.Decode(new(any)) != io.EOF ||
				reply.Closed == (reply.Proof != "") || reply.Unsupported && !reply.Closed || len(reply.Proof) > 4096 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			if !used.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusConflict)
				return
			}

			w.WriteHeader(http.StatusNoContent)
			_ = http.NewResponseController(w).Flush()
			result <- reply
		default:
			http.NotFound(w, r)
		}
	})
}

var captchaBrowserPage = template.Must(template.New("vk-captcha").Parse(`<!doctype html>
<html lang="ru"><meta charset="utf-8"><title>Проверка VK</title>
<div id="captcha"></div><p id="status" role="status">Загрузка проверки VK…</p>
<button id="cancel" type="button">Отменить</button>
{{if .Challenge.Image}}
<img src="{{.Challenge.Image}}" alt="Проверка VK" referrerpolicy="no-referrer">
<label>Код с картинки <input id="answer" autocomplete="off"></label>
<button id="submit" type="button">Подтвердить</button>
{{else}}<script src="https://static.vk.ru/captchaSDK/loader/1/umd/index.js" defer></script>{{end}}
<script nonce="{{.Key}}">
{{if .Challenge.Method}}
console.info("captcha_page_ready");
document.addEventListener("securitypolicyviolation", (event) => {
  if (["frame-src", "script-src", "script-src-elem", "connect-src"].includes(event.effectiveDirective)) {
    console.error("local_csp_blocked", event.effectiveDirective);
  }
});
{{end}}
window.addEventListener("load", async () => {
  const status = document.getElementById("status");
  const cancel = document.getElementById("cancel");
  const report = async (result) => {
    // Для локального POST сохраняем Origin и исключаем Referer с одноразовым адресом.
    const response = await fetch({{.Callback}}, {
      mode: "same-origin", redirect: "error", referrerPolicy: "same-origin", referrer: "",
      method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(result)
    });
    if (!response.ok) throw new Error();
  };
  cancel.onclick = async () => {
    try { await report({closed: true}); status.textContent = "Проверка отменена."; }
    catch { status.textContent = "Проверка уже завершена или недоступна."; }
  };
  {{if .Challenge.Image}}
  status.textContent = "Введите код с картинки VK.";
  const submit = document.getElementById("submit");
  submit.onclick = async () => {
    const proof = document.getElementById("answer").value.trim();
    if (!proof) return;
    submit.disabled = true;
    try {
      await report({proof});
      status.textContent = "Ответ отправлен. Проверьте результат в терминале.";
    } catch { status.textContent = "Проверка уже завершена или недоступна."; }
  };
  {{else}}
  let failure = "loader_failed";
  try {
    {{if .Challenge.Method}}console.info("captcha_loader");{{end}}
    const sdk = await window.vkidCaptcha;
    if (!sdk || typeof sdk.checkCaptchaError !== "function") throw new Error();
    failure = "classification_failed";
    const {captchaType, captchaWidget} = sdk.checkCaptchaError({
      responseHeaders: new Headers({"Content-Type": {{.Challenge.ContentType}}}),
      url: {{if .Challenge.Method}}"https://api.vk.com/method/{{.Challenge.Method}}"{{else}}"https://api.vk.com/method/docs.save"{{end}},
      responseError: {error_code: 14, error_subcode: {{.Challenge.Subcode}},
        redirect_uri: {{.Challenge.RedirectURI}}, remixstlid: {{.Challenge.RemixID}}},
      withWidget: true
    });
    {{if .Challenge.Method}}
    if (captchaType === "type_2") {
      status.textContent = "Этот тип проверки VK не поддерживается. Редактирование приостановлено.";
      console.error("widget_unsupported");
      failure = "callback_failed";
      await report({closed: true, unsupported: true});
      return;
    }
    {{end}}
    if (captchaType !== "type_1" || !captchaWidget) throw new Error();
    failure = "widget_failed";
    {{if .Challenge.Method}}console.info("widget_show_type_1");{{end}}
    const proof = await captchaWidget.show({
      container: document.getElementById("captcha"), view: "popup"
    });
    failure = "invalid_widget_result";
    if (typeof proof !== "string" || !proof.trim()) throw new Error();
    failure = "callback_failed";
    {{if .Challenge.Method}}console.info("widget_result_received");{{end}}
    await report({proof});
    {{if .Challenge.Method}}console.info("callback_accepted");{{end}}
    status.textContent = "Проверка пройдена. Результат сохранения появится в терминале.";
    cancel.disabled = true;
  } catch (error) {
    if (failure === "widget_failed" && error === "close") failure = "widget_closed";
    console.error(failure);
    if (failure === "callback_failed") {
      status.textContent = "Нет подтверждения доставки ответа. Проверьте результат в терминале.";
      return;
    }
    status.textContent = "Проверка закрыта или недоступна.";
    try { await report({closed: true}); } catch { console.error("callback_failed"); }
  }
  {{end}}
});
</script></html>`))
