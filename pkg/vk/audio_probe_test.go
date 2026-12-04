package vk

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func newProbeFixture(t *testing.T, handler http.HandlerFunc, report func(AudioProbeEvent)) AudioProbe {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client := NewClient(StaticToken("fixture-token"), ratelimiter.New(1000), logger.NewLogger())
	client.api.MethodURL = server.URL + "/method/"
	client.httpClient = server.Client()
	return AudioProbe{Client: client, Report: report}
}

func TestAudioProbeUploadAndPublication(t *testing.T) {
	for _, mode := range []string{"doc", "voice"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange
			const key = "fixture-secret"
			kind, uploadMethod := "doc", "docs.getWallUploadServer"
			if mode == "voice" {
				kind, uploadMethod = "audio_message", "docs.getMessagesUploadServer"
			}
			var events []AudioProbeEvent
			probe := newProbeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					t.Error("expected POST")
				}
				if r.URL.Path != "/upload" && (r.FormValue("access_token") != "fixture-token" || r.FormValue("v") == "") {
					t.Error("missing production credentials or version")
				}
				switch r.URL.Path {
				case "/method/" + uploadMethod:
					if mode == "voice" && (r.FormValue("type") != kind || r.FormValue("peer_id") != "17") {
						t.Error("wrong voice form")
					}
					if mode == "doc" && r.FormValue("group_id") != "42" {
						t.Error("wrong group")
					}
					fmt.Fprintf(w, `{"response":{"upload_url":"https://%s/upload?signature=%s"}}`, r.Host, key)
				case "/upload":
					if r.URL.Query().Get("signature") != key {
						t.Error("missing upload signature")
					}
					file, header, err := r.FormFile("file")
					if err != nil {
						t.Error("missing multipart file")
						w.WriteHeader(400)
						return
					}
					defer file.Close()
					data, err := io.ReadAll(file)
					if err != nil || string(data) != "OggS fixture" || header.Filename != "voice.ogg" || header.Header.Get("Content-Type") != "audio/ogg" {
						t.Error("wrong multipart audio")
					}
					fmt.Fprint(w, `{"file":"fixture-receipt"}`)
				case "/method/docs.save":
					if r.FormValue("file") != "fixture-receipt" || r.FormValue("title") != "voice.ogg" {
						t.Error("wrong save receipt or title")
					}
					fmt.Fprintf(w, `{"response":{"type":%q,%q:{"id":8,"owner_id":-42,"access_key":%q}}}`, kind, kind, key)
				case "/method/docs.getById":
					if r.FormValue("docs") != "-42_8" {
						t.Error("wrong document reference")
					}
					fmt.Fprintf(w, `{"response":[{"id":8,"owner_id":-42,"access_key":%q}]}`, key)
				case "/method/wall.post", "/method/wall.createComment":
					if r.FormValue("attachments") != kind+"-42_8_"+key || r.FormValue("owner_id") != "-42" {
						t.Error("wrong published attachment")
					}
					if strings.HasSuffix(r.URL.Path, "wall.post") {
						if r.FormValue("from_group") != "1" {
							t.Error("wrong post author")
						}
						fmt.Fprint(w, `{"response":{"post_id":10}}`)
					} else {
						if r.FormValue("post_id") != "10" || r.FormValue("from_group") != "42" {
							t.Error("wrong comment parameters")
						}
						fmt.Fprint(w, `{"response":{"comment_id":11}}`)
					}
				case "/method/wall.getById":
					if r.FormValue("posts") != "-42_10" {
						t.Error("wrong readback post reference")
					}
					fmt.Fprintf(w, `{"response":{"items":[{"id":10,"owner_id":-42,"attachments":[{"type":%q,%q:{"owner_id":-42,"id":8,"access_key":%q}}]}]}}`, kind, kind, key)
				case "/method/wall.getComment":
					if r.FormValue("owner_id") != "-42" || r.FormValue("comment_id") != "11" {
						t.Error("wrong readback comment reference")
					}
					// A publish success with a changed attachment proves why readback is needed.
					fmt.Fprint(w, `{"response":{"items":[{"id":11,"post_id":10,"attachments":[{"type":"doc","doc":{"owner_id":-42,"id":77}}]}]}}`)
				default:
					t.Errorf("unexpected request to %s", r.URL.Path)
					w.WriteHeader(400)
				}
			}, func(event AudioProbeEvent) { events = append(events, event) })

			// Act
			ctx := t.Context()
			object, err := probe.Upload(ctx, 42, 17, mode, "voice.ogg", "audio/ogg", []byte("OggS fixture"))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "doc" {
				hasKey, err := probe.LookupDocument(ctx, object)
				if err != nil || !hasKey {
					t.Fatalf("document lookup: has key %t, %v", hasKey, err)
				}
			}
			post, postErr := probe.Publish(ctx, 42, 0, "post", "fixture", object)
			postAttachments, postReadErr := probe.ReadPublication(ctx, 42, 0, post, "post")
			comment, commentErr := probe.Publish(ctx, 42, post, "comment", "fixture", object)
			commentAttachments, commentReadErr := probe.ReadPublication(ctx, 42, post, comment, "comment")

			// Assert
			if object.Type != kind || object.ID != 8 || object.OwnerID != -42 || object.AccessKey == "" ||
				post != 10 || comment != 11 || postErr != nil || commentErr != nil || postReadErr != nil || commentReadErr != nil {
				t.Fatalf("unexpected result: post %d (%v, %v), comment %d (%v, %v)", post, postErr, postReadErr, comment, commentErr, commentReadErr)
			}
			if !reflect.DeepEqual(postAttachments, []AudioProbeAttachment{{kind, -42, 8, true}}) ||
				!reflect.DeepEqual(commentAttachments, []AudioProbeAttachment{{"doc", -42, 77, false}}) {
				t.Fatalf("unexpected attachments: %v / %v", postAttachments, commentAttachments)
			}
			want := []string{uploadMethod, "multipart", "docs.save"}
			if mode == "doc" {
				want = append(want, "docs.getById")
			}
			want = append(want, "wall.post", "wall.getById", "wall.createComment", "wall.getComment")
			var methods []string
			for _, event := range events {
				methods = append(methods, event.Method)
				if event.Result != "ok" || event.HTTPStatus != 200 || strings.Contains(fmt.Sprint(event), key) {
					t.Error("unexpected or unsafe event")
				}
			}
			if !reflect.DeepEqual(methods, want) {
				t.Fatalf("methods %v, want %v", methods, want)
			}
		})
	}
}

func TestAudioProbeFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, method, body, result string
		status, code               int
	}{
		{"unknown method", "audio.getUploadServer", `{"error":{"error_code":3,"error_msg":"private-secret"}}`, "method_unavailable", 200, 3},
		{"denied", "audio.getUploadServer", `{"error":{"error_code":15,"error_msg":"private-secret"}}`, "access_denied", 200, 15},
		{"format", "multipart", `{"error":"wrong_mp3_file","error_code":0}`, "format_rejected", 200, 0},
		{"transfer HTTP 504", "multipart", "private-secret", "temporary_failure", 504, 0},
		{"transfer HTTP 429", "multipart", "private-secret", "rate_limited", 429, 0},
		{"save HTTP 504", "docs.save", "private-secret", "unknown_outcome", 504, 0},
		{"save unusable response", "docs.save", `{"response":{"type":"doc"}}`, "unknown_outcome", 200, 0},
		{"publication rejected", "wall.post", `{"error":{"error_code":100,"error_msg":"private-secret"}}`, "publication_rejected", 200, 100},
		{"publication HTTP 504", "wall.post", "private-secret", "unknown_outcome", 504, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			var mu sync.Mutex
			var events []AudioProbeEvent
			var calls []string
			probe := newProbeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				method := strings.TrimPrefix(r.URL.Path, "/method/")
				mu.Lock()
				calls = append(calls, method)
				mu.Unlock()
				if method == tc.method {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				switch method {
				case "docs.getWallUploadServer":
					fmt.Fprintf(w, `{"response":{"upload_url":"https://%s/method/multipart?private-secret"}}`, r.Host)
				case "multipart":
					fmt.Fprint(w, `{"file":"private-secret"}`)
				default:
					t.Errorf("unexpected method %s", method)
					w.WriteHeader(400)
				}
			}, func(e AudioProbeEvent) { events = append(events, e) })

			// Act
			var err error
			switch tc.method {
			case "audio.getUploadServer":
				err = probe.CheckUploadServer(t.Context(), 42, 0, "audio")
			case "wall.post":
				_, err = probe.Publish(t.Context(), 42, 0, "post", "fixture", AudioProbeObject{Type: "doc", OwnerID: -42, ID: 8})
			default:
				_, err = probe.Upload(t.Context(), 42, 0, "doc", "test.mp3", "audio/mpeg", []byte("fixture"))
			}

			// Assert
			if err == nil || strings.Contains(err.Error(), "private-secret") || len(events) == 0 {
				t.Fatal("expected a safe, reported error")
			}
			last := events[len(events)-1]
			if last.Method != tc.method || last.HTTPStatus != tc.status || last.Result != tc.result || last.VKCode != tc.code ||
				strings.Contains(fmt.Sprint(last), "private-secret") {
				t.Fatalf("unexpected diagnostic classification for %s", tc.name)
			}
			mu.Lock()
			defer mu.Unlock()
			count := 0
			for _, call := range calls {
				if call == tc.method {
					count++
				}
			}
			if count != 1 || calls[len(calls)-1] != tc.method {
				t.Fatalf("unexpected requests: %v", calls)
			}
		})
	}
}
