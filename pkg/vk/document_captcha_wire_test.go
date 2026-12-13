package vk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/pkg/logger"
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

func TestWallCaptchaDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, header, path, redirect, kind, stage string
	}{
		{"redirect", "", "", "https://id.vk.com/check?session_token=private", "type_1", "captcha"},
		{"partial", "required", "", "https://id.vk.com/check?session_token=private", "type_1", "captcha"},
		{"priority", "required", "/private", "https://id.vk.com/check?session_token=private", "type_2", "unsupported"},
		{"headers only", "required", "/private", "", "type_2", "unsupported"},
		{"unknown", "private", "/private", "", "unknown", "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &captchaDiagnosticLog{}
			client := newTestClient(t, StaticToken("private"), func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("X-Challenge", tc.header)
				}
				if tc.path != "" {
					w.Header().Set("X-Challenge-Url", tc.path)
				}
				w.Header().Set("X-Trace-Id", "private")
				writeJSON(w, fmt.Sprintf(`{"error":{"error_code":14,"redirect_uri":%q,"remixstlid":987654321}}`, tc.redirect))
			})
			client.log = log
			var saved WallEditState
			ctx := WithWallEditCheckpoint(t.Context(), WallEditState{Method: "wall.editComment"}, "", func(s WallEditState) error {
				saved = s
				return nil
			})

			err := client.EditComment(ctx, 9, 202, "private")

			want := fmt.Sprintf("stage api_error_14 method wall.editComment x_challenge %t x_challenge_url %t x_trace_id true challenge_type %s", tc.header != "", tc.path != "", tc.kind)
			if !errors.Is(err, ErrCaptchaRequired) || saved.Stage != tc.stage || !strings.Contains(log.line, want) ||
				strings.Contains(log.line, "private") || strings.Contains(log.line, "987654321") {
				t.Fatalf("unexpected checkpoint or diagnostics for %s", tc.name)
			}
		})
	}
}

type captchaDiagnosticLog struct {
	logger.Logger
	line string
}

func (l *captchaDiagnosticLog) Warn(msg string, fields ...any) {
	l.line += msg + fmt.Sprintln(fields...)
}
