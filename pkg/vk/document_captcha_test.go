package vk

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
)

func TestRequestPreservesOnlyStructuredCaptcha(t *testing.T) {
	for _, code := range []int{14, 17, 24} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			calls := 0
			client := newTestClient(t, StaticToken("fixture-token"), func(w http.ResponseWriter, _ *http.Request) {
				calls++
				writeJSON(w, fmt.Sprintf(`{"error":{"error_code":%d,"error_subcode":123,"error_msg":"private-message","captcha_sid":"private-sid","captcha_img":"https://vk.com/captcha.php?secret=1","redirect_uri":"https://vk.com/private","confirmation_text":"private-confirm","request_params":[{"key":"file","value":"private-file"}]}}`, code))
			})

			_, err := client.request("users.get", api.Params{}.WithContext(t.Context()))

			var challenge *CaptchaError
			got := errors.As(err, &challenge)
			if got != (code == 14) || calls != 1 || strings.Contains(fmt.Sprintf("%+v %#v", err, challenge), "private-") {
				t.Fatalf("unsafe challenge classification: %v, calls=%d", err, calls)
			}
			if got && (!errors.Is(err, api.ErrCaptcha) || challenge.SID != "private-sid" ||
				challenge.Image != "https://vk.com/captcha.php?secret=1" || challenge.Method != "users.get" ||
				challenge.RedirectURI != "https://vk.com/private" || challenge.Subcode != 123) {
				t.Fatalf("structured challenge lost: %v", err)
			}
		})
	}
}

func TestResumeDocumentSaveDoesNotReplayReceiptWithStaleChallenge(t *testing.T) {
	const token = "fixture-token"
	client := newTestClient(t, StaticToken(token), func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("stored document receipt must not trigger docs.save")
	})
	state := DocumentSaveState{Stage: "captcha", Owner: -9, ID: 18, File: "fixture-file",
		TokenHash: fmt.Sprintf("%x", sha256.Sum256([]byte(token))), SID: "stale-sid",
		Image: "https://api.vk.com/captcha.php"}

	_, err := client.ResumeDocumentSave(t.Context(), 9, state, "unused", func(context.Context, DocumentSaveState) error {
		t.Error("stored document receipt must not be overwritten")
		return nil
	})

	if !errors.Is(err, ErrDocumentSaveUnresolved) {
		t.Fatalf("resume error = %v", err)
	}
}

func TestDocumentCaptchaRejectsPlaceholder(t *testing.T) {
	state := DocumentSaveState{Stage: "captcha", SID: "old-sid", Image: "https://vk.ru/images/image_not_supported.png?secret=test"}

	link, err := DocumentCaptchaLink(state)

	if link != "" || err == nil || strings.Contains(err.Error(), "secret=test") {
		t.Fatal("placeholder accepted or exposed")
	}
}

func TestDocumentCaptchaLinkRejectsUnsafeBrowserRedirect(t *testing.T) {
	state := DocumentSaveState{Stage: "captcha", SID: "sid", Image: "https://vk.ru/captcha.php",
		RedirectURI: "https://vk.ru.example.org/verify?secret=test"}

	link, err := DocumentCaptchaLink(state)

	if link != "" || err == nil || strings.Contains(err.Error(), "secret=test") {
		t.Fatal("unsafe browser redirect accepted or exposed")
	}
}
