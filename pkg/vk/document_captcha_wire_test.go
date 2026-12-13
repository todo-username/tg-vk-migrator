package vk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

func TestRefreshDocumentChallengeRejectsUnsafeState(t *testing.T) {
	const token = "fixture"
	client := newTestClient(t, StaticToken(token), func(http.ResponseWriter, *http.Request) {
		t.Error("unsafe checkpoint reached VK")
	})
	for _, name := range []string{"sent", "receipt", "document ID", "used", "different token", "failed checkpoint"} {
		t.Run(name, func(t *testing.T) {
			state := DocumentSaveState{Stage: "captcha", File: "fixture-file", Size: 1, Hash: "fixture-hash",
				TokenHash: fmt.Sprintf("%x", sha256.Sum256([]byte(token)))}
			switch name {
			case "sent", "receipt":
				state.Stage = name
			case "document ID":
				state.ID = 42
			case "used":
				state.RefreshUsed = true
			case "different token":
				state.TokenHash = "different"
			}

			writes := 0
			_, err := client.RefreshDocumentChallenge(t.Context(), 9, state, func(_ context.Context, saved DocumentSaveState) error {
				writes++
				if saved.Stage != "sent" || !saved.RefreshUsed {
					t.Error("checkpoint does not consume the attempt atomically")
				}

				return errors.New("fixture checkpoint failure")
			})
			if err == nil || name == "failed checkpoint" && writes != 1 || name != "failed checkpoint" && writes != 0 {
				t.Fatalf("unexpected refresh result: writes=%d, err=%v", writes, err)
			}
		})
	}
}

func TestWallCaptchaCheckpointBeforeEdit(t *testing.T) {
	edits := 0
	client := newTestClient(t, StaticToken("fixture-token"), func(w http.ResponseWriter, r *http.Request) {
		edits++
		writeJSON(w, `{"error":{"error_code":14,"redirect_uri":"https://id.vk.ru/captcha?session_token=fixture","remixstlid":123}}`)
	})
	deadline := time.Now().Add(time.Minute)
	state := WallEditState{Method: "wall.edit", Stage: "captcha", Challenge: DocumentBrowserChallenge{
		RedirectURI: "https://id.vk.ru/captcha?session_token=fixture", RemixID: "123", ContentType: "application/json", Until: deadline,
	}}
	var saved []WallEditState
	ctx := WithWallEditCheckpoint(t.Context(), state, "fixture-proof", func(s WallEditState) error {
		saved = append(saved, s)
		return nil
	})

	err := client.EditPostText(ctx, 9, 201, "text", nil, false)
	second := client.EditPostText(ctx, 9, 201, "text", nil, false)

	if !errors.Is(err, ErrCaptchaRequired) || second == nil || edits != 1 || len(saved) != 2 || saved[0].Stage != "sent" ||
		saved[0].Challenge.RedirectURI != "" || saved[1].Stage != "captcha" || !saved[1].Challenge.Until.Equal(deadline) {
		t.Fatal("confirmation replayed or challenge deadline extended")
	}
}
