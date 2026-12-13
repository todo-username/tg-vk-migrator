package vk

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func TestCreateCommentReplyRetry(t *testing.T) {
	const (
		replyError = `{"error":{"error_code":100,"error_msg":"invalid reply_to_comment"}}`
		otherError = `{"error":{"error_code":100,"error_msg":"invalid attachments","request_params":[{"key":"reply_to_comment","value":"42"}]}}`
		mixedError = `{"error":{"error_code":100,"error_msg":"invalid reply_to_comment and attachments"}}`
		success    = `{"response":{"comment_id":43}}`
		rateError  = `{"error":{"error_code":6}}`
	)
	for _, tc := range []struct {
		name      string
		responses []string
		times     []time.Duration
		age       time.Duration
		elapsed   time.Duration
		parent    int64
		cancel    bool
		deadline  bool
		wantID    int64
		wantErr   error
	}{
		{name: "temporary", responses: []string{replyError, success}, times: []time.Duration{0, time.Second}, parent: 42, wantID: 43},
		{name: "exhausted", responses: []string{replyError, replyError, replyError, replyError},
			times: []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second}, parent: 42, wantErr: api.ErrParam},
		{name: "unrelated", responses: []string{otherError}, times: []time.Duration{0}, parent: 42, wantErr: api.ErrParam},
		{name: "multiple fields", responses: []string{mixedError}, times: []time.Duration{0}, parent: 42, wantErr: api.ErrParam},
		{name: "ordinary success", responses: []string{success}, times: []time.Duration{0}, parent: 42, wantID: 43},
		{name: "old parent", responses: []string{replyError}, times: []time.Duration{0}, age: 15 * time.Second, parent: 42, wantErr: api.ErrParam},
		{name: "parent expires during backoff", responses: []string{replyError}, times: []time.Duration{0},
			age: 14 * time.Second, elapsed: time.Second, parent: 42, wantErr: api.ErrParam},
		{name: "different parent", responses: []string{replyError}, times: []time.Duration{0}, parent: 41, wantErr: api.ErrParam},
		{name: "no verification", responses: []string{replyError}, times: []time.Duration{0}, wantErr: api.ErrParam},
		{name: "cancel backoff", responses: []string{replyError}, times: []time.Duration{0}, parent: 42, cancel: true, wantErr: context.Canceled},
		{name: "deadline during backoff", responses: []string{replyError}, times: []time.Duration{0}, parent: 42, deadline: true, wantErr: context.DeadlineExceeded},
		{name: "shared request budget", responses: []string{rateError, rateError, replyError, replyError, replyError},
			times: []time.Duration{0, time.Second, 3 * time.Second, 4 * time.Second, 6 * time.Second}, parent: 42, wantErr: api.ErrParam},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.parent != 0 {
					ctx = WithVerifiedReplyParent(ctx, tc.parent, start.Add(-tc.age))
				}
				const interruptAfter = 500 * time.Millisecond
				if tc.cancel {
					timer := time.AfterFunc(interruptAfter, cancel)
					defer timer.Stop()
				}
				if tc.deadline {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, interruptAfter)
					defer stop()
				}
				var times []time.Duration
				var forms []url.Values
				client := NewClient(StaticToken("fixture"), ratelimiter.New(3), logger.NewLogger())
				client.api.Client.Transport = photoTestTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/method/wall.createComment" || len(times) >= len(tc.responses) {
						t.Fatalf("unexpected request %d to %s", len(times)+1, req.URL.Path)
					}
					if err := req.ParseForm(); err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					writeJSON(w, tc.responses[len(times)])
					forms = append(forms, req.Form)
					times = append(times, time.Since(start))
					return w.Result(), nil
				})

				id, err := client.CreateComment(ctx, 9, 469, 42, "Author\nReply", "fixture-guid", "photo-9_1", "video-9_2")

				if id != tc.wantID || !errors.Is(err, tc.wantErr) || !slices.Equal(times, tc.times) {
					t.Fatalf("got id=%d err=%v request times=%v, want id=%d err=%v request times=%v",
						id, err, times, tc.wantID, tc.wantErr, tc.times)
				}
				if tc.wantErr != nil && !PublicationRejected(err) {
					t.Fatalf("definite rejection must release the publication reservation: %v", err)
				}
				wantElapsed := tc.times[len(tc.times)-1]
				if tc.elapsed != 0 {
					wantElapsed = tc.elapsed
				}
				if tc.cancel || tc.deadline {
					wantElapsed = interruptAfter
				}
				if elapsed := time.Since(start); elapsed != wantElapsed {
					t.Errorf("elapsed %v, want %v", elapsed, wantElapsed)
				}
				for key, want := range map[string]string{
					"owner_id": "-9", "post_id": "469", "from_group": "9", "reply_to_comment": "42",
					"message": "Author\nReply", "guid": "fixture-guid", "attachments": "photo-9_1,video-9_2",
				} {
					if got := forms[0].Get(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				for i, form := range forms[1:] {
					if !maps.EqualFunc(form, forms[0], slices.Equal[[]string]) {
						t.Errorf("request %d changed publication parameters", i+2)
					}
				}
			})
		})
	}
}

func TestCreateCommentFallbackForDeletedParent(t *testing.T) {
	const (
		rejected = `{"error":{"error_code":100,"error_msg":"invalid reply_to_comment"}}`
		deleted  = `{"response":{"items":[{"id":42,"post_id":469,"owner_id":-9,"deleted":true}]}}`
	)
	for _, tc := range []struct {
		name, initial, parent, post, fallback string
		wantID                                int64
	}{
		{"deleted", rejected, deleted, "", `{"response":{"comment_id":43}}`, 43},
		{"fallback uncertain", rejected, deleted, "", `{"response":`, 0},
		{"visible", rejected, `{"response":{"items":[{"id":42,"post_id":469}]}}`, "", "", 0},
		{"missing", rejected, `{"response":{"items":[]}}`, "", "", 0},
		{"wrong post", rejected, `{"response":{"items":[{"id":42,"post_id":470,"deleted":true}]}}`, "", "", 0},
		{"read failure", rejected, `{"error":{"error_code":5}}`, "", "", 0},
		{"captcha", `{"error":{"error_code":14}}`, "", "", "", 0},
		{"uncertain", `{"response":`, "", "", "", 0},
		{"other parameter", `{"error":{"error_code":100,"error_msg":"invalid attachments"}}`, "", "", "", 0},
		{"access denied", rejected, `{"error":{"error_code":15}}`, `{"response":{"items":[{"id":469,"owner_id":-9,"comments":{"groups_can_post":1}}]}}`, `{"response":{"comment_id":43}}`, 43},
		{"group forbidden", rejected, `{"error":{"error_code":15}}`, `{"response":{"items":[{"id":469,"owner_id":-9,"comments":{"can_post":1,"groups_can_post":0}}]}}`, "", 0},
		{"post access denied", rejected, `{"error":{"error_code":15}}`, `{"error":{"error_code":15}}`, "", 0},
		{"unrelated saved parent", rejected, "", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			savedParent := int64(42)
			if tc.name == "unrelated saved parent" {
				savedParent = 41
			}
			ctx := WithDeletedReplyFallback(t.Context(), savedParent)
			var calls []string
			var initial url.Values
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				calls = append(calls, r.URL.Path)
				switch len(calls) {
				case 1:
					initial = r.Form
					writeJSON(w, tc.initial)
				case 2:
					if r.Form.Get("owner_id") != "-9" || r.Form.Get("comment_id") != "42" {
						t.Error("wrong parent lookup")
					}
					writeJSON(w, tc.parent)
				case 3, 4:
					if len(calls) == 3 && tc.post != "" {
						if r.Form.Get("posts") != "-9_469" {
							t.Error("wrong post lookup")
						}
						writeJSON(w, tc.post)
						return
					}
					want := maps.Clone(initial)
					delete(want, "reply_to_comment")
					if !maps.EqualFunc(want, r.Form, slices.Equal[[]string]) {
						t.Error("fallback changed other publication parameters")
					}
					writeJSON(w, tc.fallback)
				default:
					t.Error("unexpected repeat")
				}
			})
			want := []string{"/method/wall.createComment"}
			if tc.parent != "" {
				want = append(want, "/method/wall.getComment")
			}
			if tc.post != "" {
				want = append(want, "/method/wall.getById")
			}
			if tc.fallback != "" {
				want = append(want, "/method/wall.createComment")
			}

			id, err := client.CreateComment(ctx, 9, 469, 42, "Author\nReply", "fixture-guid", "photo-9_1", "video-9_2")

			if id != tc.wantID || (err == nil) != (tc.wantID != 0) || !slices.Equal(calls, want) ||
				initial.Get("reply_to_comment") != "42" {
				t.Fatalf("id=%d error=%v calls=%v", id, err, calls)
			}
			if (tc.name == "uncertain" || tc.name == "fallback uncertain") && PublicationRejected(err) {
				t.Fatal("uncertain publication classified as rejected")
			}
		})
	}
}
