package vk

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestDocumentCaptchaWireKeepsLargeRemixstlid(t *testing.T) {
	for _, raw := range []string{"18446744073709551615", `"18446744073709551615"`} {
		if got := decodeCaptchaRemixID(json.RawMessage(raw)); got != "18446744073709551615" {
			t.Fatal("remixstlid lost precision")
		}
	}
}

func TestRepeatedCaptchaDoesNotRenewSameSession(t *testing.T) {
	const uri = "https://id.vk.ru/captcha?session_token=test"
	deadline := time.Now().Add(time.Minute)
	state := DocumentSaveState{Stage: "sent"}
	request := &documentRequest{state: &state, sentAt: time.Now(), proofUntil: deadline, priorSession: "test",
		store: func(context.Context, DocumentSaveState) error { return nil }}
	ctx := context.WithValue(t.Context(), documentRequestKey{}, request)

	err := captureDocumentCaptcha(ctx, &CaptchaError{Method: "docs.save", RedirectURI: uri})

	if !errors.Is(err, ErrCaptchaRequired) || !state.ChallengeUntil.Equal(deadline) {
		t.Fatal("the same VK session got a new deadline")
	}
}
