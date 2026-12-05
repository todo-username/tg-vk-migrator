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
