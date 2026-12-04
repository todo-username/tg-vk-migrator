package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/telegram-vk-migrator/pkg/logger"
)

type fixtureTransport struct {
	base http.RoundTripper
	host string
}

func (f fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", f.host
	return f.base.RoundTrip(req)
}

func pollFixture(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("VK_TOKEN_FILE", filepath.Join(state, "no-vk-id.json"))
	t.Setenv("VK_ACCESS_TOKEN", "TEST_VK_SECRET")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	original := http.DefaultTransport
	http.DefaultTransport = fixtureTransport{server.Client().Transport, strings.TrimPrefix(server.URL, "http://")}
	t.Cleanup(func() { http.DefaultTransport = original })
	return state
}

func TestPublicationModesAndReadback(t *testing.T) {
	// Arrange.
	var mu sync.Mutex
	var calls, messages, guids []string
	var polls int
	state := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		method := strings.TrimPrefix(r.URL.Path, "/method/")
		calls = append(calls, method)
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "POST" || r.FormValue("v") != "5.199" || r.Header.Get("Authorization") != "Bearer TEST_VK_SECRET" {
			t.Error("unexpected request method, API version or authorization")
		}
		switch method {
		case "polls.getById":
			if r.FormValue("owner_id") != "-42" || r.FormValue("poll_id") != "99" || r.FormValue("is_board") != "0" {
				t.Error("inspect requested the wrong poll")
			}
			fmt.Fprint(w, `{"response":{"id":99,"owner_id":-42,"anonymous":true}}`)
		case "polls.create":
			if r.FormValue("owner_id") != "-42" || r.FormValue("question") != "Диагностический опрос VK" ||
				r.FormValue("add_answers") != `["Вариант 1","Вариант 2"]` || r.FormValue("is_anonymous") != "1" ||
				r.FormValue("is_multiple") != "0" || r.Form.Has("end_date") {
				t.Error("unexpected test poll properties")
			}
			polls++
			fmt.Fprintf(w, `{"response":{"id":%d,"owner_id":-42}}`, polls+10)
		case "wall.post":
			if r.FormValue("owner_id") != "-42" || r.FormValue("from_group") != "1" ||
				r.FormValue("attachments") != fmt.Sprintf("poll-42_%d", polls+10) {
				t.Error("unexpected wall publication parameters")
			}
			messages = append(messages, r.FormValue("message"))
			guids = append(guids, r.FormValue("guid"))
			fmt.Fprintf(w, `{"response":{"post_id":%d}}`, polls+100)
		case "wall.getById":
			var postID, pollID int
			switch r.FormValue("posts") {
			case "-42_101":
				postID, pollID = 101, 11
			case "-42_102":
				postID, pollID = 102, 12
			default:
				t.Error("wrong wall.getById target")
			}
			fmt.Fprintf(w, `{"response":{"items":[{"owner_id":-42,"id":%d,"attachments":[{"type":"poll","poll":{"id":%d,"owner_id":-42}}]}]}}`, postID, pollID)
		default:
			t.Error("unexpected method")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	var out bytes.Buffer
	log := logger.NewLogger()

	// Act. Each command constructs a fresh client using the same state directory.
	for _, opts := range []options{
		{mode: "inspect", group: 42, poll: 99, state: state, live: true},
		{mode: "without-text", group: 42, state: state, live: true},
		{mode: "with-text", group: 42, state: state, live: true},
		{mode: "without-text", group: 42, state: state, live: true},
		{mode: "with-text", group: 42, state: state, live: true},
	} {
		if err := run(t.Context(), opts, &out, log); err != nil {
			t.Fatal(err)
		}
	}

	// Assert.
	mu.Lock()
	defer mu.Unlock()
	want := []string{"polls.getById", "polls.create", "wall.post", "wall.getById", "polls.create", "wall.post", "wall.getById", "wall.getById", "wall.getById"}
	if !slices.Equal(calls, want) || !slices.Equal(messages, []string{"", "Диагностическая публикация VK"}) ||
		len(guids) != 2 || len(guids[0]) != 32 || len(guids[1]) != 32 || guids[0] == guids[1] {
		t.Fatalf("calls=%v messages=%v GUIDs=%v", calls, messages, guids)
	}
	for name, want := range map[string]string{
		"vk-poll-probe-42-without-text.poll.id": "11", "vk-poll-probe-42-without-text.wall.id": "101",
		"vk-poll-probe-42-with-text.poll.id": "12", "vk-poll-probe-42-with-text.wall.id": "102",
		"vk-poll-probe-42-without-text.wall.attempt": guids[0], "vk-poll-probe-42-with-text.wall.attempt": guids[1],
	} {
		got, err := os.ReadFile(filepath.Join(state, name))
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s = %q, err=%v", name, got, err)
		}
	}
	if strings.Contains(out.String(), "TEST_VK_SECRET") || strings.Count(out.String(), "wall.getById confirmed") != 4 {
		t.Fatal("expected only safe confirmations of the four reads")
	}
}

func TestPublicationFailuresAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name, failureAt, response, want  string
		wantPollReceipt, wantWallReceipt bool
	}{
		{name: "unknown create", failureAt: "polls.create", response: "{", want: "polls.create: unknown_result"},
		{name: "create access denied", failureAt: "polls.create",
			response: `{"error":{"error_code":250,"error_msg":"Access denied: private poll access_token=TEST_VK_SECRET"}}`, want: "polls.create: access_denied"},
		{name: "unknown publication", failureAt: "wall.post", response: "{}", want: "wall.post: unknown_result", wantPollReceipt: true},
		{name: "explicit wall refusal", failureAt: "wall.post", wantPollReceipt: true, want: "poll cannot be attached to a post without text",
			response: `{"error":{"error_code":100,"error_subcode":42,"error_msg":"One of the parameters specified was missing or invalid: attachments; Poll cannot be attached to a post without text; access_key='private-key' https://example.test/x?sig=private-url TEST_VK_SECRET","request_params":[{"key":"access_token","value":"echo-param"}]}}`},
		{name: "published without expected poll", failureAt: "wall.getById", wantPollReceipt: true, wantWallReceipt: true,
			response: `{"response":{"items":[{"owner_id":-42,"id":19,"attachments":[{"type":"poll","poll":{"id":999,"owner_id":-42}}]}]}}`,
			want:     "wall.getById did not verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange.
			var mu sync.Mutex
			var calls []string
			state := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				method := strings.TrimPrefix(r.URL.Path, "/method/")
				calls = append(calls, method)
				w.Header().Set("Content-Type", "application/json")
				if method == tc.failureAt {
					fmt.Fprint(w, tc.response)
					return
				}
				switch method {
				case "polls.create":
					fmt.Fprint(w, `{"response":{"id":8,"owner_id":-42}}`)
				case "wall.post":
					fmt.Fprint(w, `{"response":{"post_id":19}}`)
				default:
					t.Error("unexpected API method")
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			opts := options{mode: "without-text", state: state, group: 42, live: true}
			var out bytes.Buffer
			log := logger.NewLogger()

			// Act.
			first := run(t.Context(), opts, &out, log)
			repeat := run(t.Context(), opts, &out, log)

			// Assert.
			if first == nil || !strings.Contains(first.Error(), tc.want) || repeat == nil {
				t.Fatalf("first=%v repeat=%v", first, repeat)
			}
			for _, secret := range []string{"TEST_VK_SECRET", "private-key", "private-url", "echo-param", "example.test"} {
				if strings.Contains(first.Error()+repeat.Error()+out.String(), secret) {
					t.Fatal("failure or output exposed sensitive data")
				}
			}
			if tc.name == "explicit wall refusal" && (!strings.Contains(first.Error(), "rejected") || !strings.Contains(first.Error(), "subcode=42")) {
				t.Fatal("explicit refusal lost its category or subcode")
			}
			want := []string{"polls.create"}
			if tc.wantPollReceipt {
				want = append(want, "wall.post")
			}
			if tc.wantWallReceipt {
				want = append(want, "wall.getById", "wall.getById")
			} else if !strings.Contains(repeat.Error(), "previous attempt") {
				t.Fatalf("write not blocked: %v", repeat)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(calls, want) {
				t.Fatalf("calls=%v want=%v", calls, want)
			}
			for suffix, expected := range map[string]bool{".poll.id": tc.wantPollReceipt, ".wall.id": tc.wantWallReceipt} {
				_, err := os.Stat(filepath.Join(state, "vk-poll-probe-42-without-text"+suffix))
				if (err == nil) != expected {
					t.Fatalf("unexpected receipt %s, err=%v", suffix, err)
				}
			}
		})
	}
}

func TestPollProbeConcurrentReservation(t *testing.T) {
	// Arrange.
	entered := make(chan struct{})
	release := make(chan struct{})
	state := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/polls.create":
			select {
			case <-entered:
				t.Error("second polls.create")
				w.WriteHeader(http.StatusBadRequest)
				return
			default:
				close(entered)
			}
			<-release
			fmt.Fprint(w, `{"response":{"id":8,"owner_id":-42}}`)
		case "/method/wall.post":
			fmt.Fprint(w, `{"response":{"post_id":19}}`)
		case "/method/wall.getById":
			fmt.Fprint(w, `{"response":{"items":[{"owner_id":-42,"id":19,"attachments":[{"type":"poll","poll":{"id":8,"owner_id":-42}}]}]}}`)
		default:
			t.Error("unexpected API method")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	opts := options{mode: "with-text", group: 42, state: state, live: true}
	log := logger.NewLogger()

	// Act.
	first := make(chan error, 1)
	go func() { first <- run(t.Context(), opts, &bytes.Buffer{}, log) }()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("first run ended before the API call: %v", err)
	}
	second := run(t.Context(), opts, &bytes.Buffer{}, log)
	close(release)

	// Assert.
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if second == nil || !strings.Contains(second.Error(), "previous attempt") {
		t.Fatalf("concurrent write was not blocked: %v", second)
	}
}
