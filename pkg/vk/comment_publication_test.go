package vk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/domain"
)

func TestVerifyCommentWithOmittedPostIDUsesScopedThreadRead(t *testing.T) {
	for _, tc := range []struct {
		name, scoped string
		wantError    bool
	}{
		{"exact ID", `{"response":{"items":[{"id":42}]}}`, false},
		{"different ID", `{"response":{"items":[{"id":43}]}}`, true},
		{"conflicting ID", `{"response":{"items":[{"id":42,"post_id":409}]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/method/wall.getComment":
					writeJSON(w, `{"response":{"items":[{"id":42,"parents_stack":[37],"reply_to_comment":39}]}}`)
				case "/method/wall.getComments":
					if r.FormValue("post_id") != "469" || r.FormValue("owner_id") != "-9" ||
						r.FormValue("comment_id") != "37" || r.FormValue("start_comment_id") != "42" {
						t.Errorf("unexpected scoped query: %v", r.Form)
					}
					writeJSON(w, tc.scoped)
				default:
					t.Errorf("unexpected VK call: %s", r.URL.Path)
				}
			})

			err := client.VerifyComment(t.Context(), 9, 469, 42)

			if (err != nil) != tc.wantError || calls.Load() != 2 {
				t.Fatalf("verification = %v, calls = %d", err, calls.Load())
			}
		})
	}
}

func TestCreateCommentParameterErrorRetainsOnlySafeHints(t *testing.T) {
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"error":{"error_code":100,"error_msg":"invalid reply_to_comment: https://fixture.test/?signed=secret", "request_params":[{"key":"access_token","value":"private-token"}]}}`)
	})

	id, err := client.CreateComment(t.Context(), 9, 469, 424, "test", "fixture-guid")

	if id != 0 || !errors.Is(err, api.ErrParam) || !strings.Contains(err.Error(), "VK mentioned reply_to_comment") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("id=%d error=%v", id, err)
	}
}

func TestVerifyCommentRequiresEveryAttachmentIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, attachments string
		wantMissing       bool
	}{
		{"complete", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-9,"id":2}}]`, false},
		{"wrong owner", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-8,"id":2}}]`, true},
		{"wrong type", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"doc","doc":{"owner_id":-9,"id":2}}]`, true},
		{"wrong order", `[{"type":"video","video":{"owner_id":-9,"id":2}},{"type":"photo","photo":{"owner_id":-9,"id":1}}]`, true},
		{"extra photo", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-9,"id":2}},{"type":"photo","photo":{"owner_id":-9,"id":3}}]`, true},
		{"one missing", `[{"type":"photo","photo":{"owner_id":-9,"id":1}}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/method/wall.getComment" {
					t.Errorf("unexpected method %s", r.URL.Path)
				}
				writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"attachments":`+tc.attachments+`}]}}`)
			})
			err := client.VerifyComment(t.Context(), 9, 469, 42, "photo-9_1", "video-9_2_fixture_key")
			if tc.wantMissing && !errors.Is(err, ErrCommentAttachmentsMissing) || !tc.wantMissing && err != nil {
				t.Fatalf("VerifyComment: %v", err)
			}
		})
	}
}

func TestRestoreCommentAttachmentsRejectsExternallyEditedText(t *testing.T) {
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getComment" {
			t.Errorf("unexpected write to edited comment: %s", r.URL.Path)
		}
		writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"text":"Changed by a user"}]}}`)
	})
	err := client.RestoreCommentAttachments(t.Context(), 9, 469, 42,
		"Author\nOriginal text\nhttps://vk.ru/video-9_2", "Author\nOriginal text", "video-9_2")
	if !errors.Is(err, ErrCommentPublicationConflict) {
		t.Fatalf("RestoreCommentAttachments: %v", err)
	}
}

func TestRestoreCommentAttachmentsDoesNotRetryStaleEditAfterRateLimit(t *testing.T) {
	var edits atomic.Int32
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getComment":
			if edits.Load() == 0 {
				writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"text":"caption"}]}}`)
			} else {
				writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"text":"edited by user"}]}}`)
			}
		case "/method/wall.editComment":
			if edits.Add(1) == 1 {
				writeJSON(w, `{"error":{"error_code":6}}`)
			} else {
				t.Error("wall.editComment repeated an edit based on the stale comment")
				writeJSON(w, `{"response":1}`)
			}
		default:
			t.Errorf("unexpected method %s", r.URL.Path)
		}
	})

	err := client.RestoreCommentAttachments(t.Context(), 9, 469, 42, "caption", "caption", "photo7_17")

	if !errors.Is(err, api.ErrTooMany) || edits.Load() != 1 {
		t.Fatalf("restore = %v, edits=%d", err, edits.Load())
	}

	err = client.RestoreCommentAttachments(t.Context(), 9, 469, 42, "caption", "caption", "photo7_17")

	if !errors.Is(err, ErrCommentPublicationConflict) || edits.Load() != 1 {
		t.Fatalf("restore after user edit = %v, edits=%d", err, edits.Load())
	}
}

func TestRestoreCommentPhotoBesidePublishedCopy(t *testing.T) {
	first, second := repairTestPhoto(t, 1), repairTestPhoto(t, 2)
	firstPrint := photoFingerprint(t.Context(), first, 0, 0)
	secondPrint := photoFingerprint(t.Context(), second, 0, 0)
	for _, tc := range []struct {
		name        string
		body        []byte
		secondPrint domain.PhotoFingerprint
		width       int
		unavailable bool
		changed     bool
		wantEdit    string
		lostReply   bool
	}{
		{"missing second", first, secondPrint, 1024, false, false, "photo-9_30_copy_key,photo7_18_source_key", false},
		{"missing first", second, secondPrint, 1024, false, false, "photo7_17_source_key,photo-9_30_copy_key", false},
		{"lost edit reply", first, secondPrint, 1024, false, false, "photo-9_30_copy_key,photo7_18_source_key", true},
		{"ambiguous copy", first, firstPrint, 1024, false, false, "", false},
		{"missing reference", first, domain.PhotoFingerprint{}, 1024, false, false, "", false},
		{"foreign photo with same dimensions", repairTestPhoto(t, 3), secondPrint, 1024, false, false, "", false},
		{"wrong CDN dimensions", first, secondPrint, 1025, false, false, "", false},
		{"missing source inaccessible", first, secondPrint, 1024, true, false, "", false},
		{"reply changed during verification", first, secondPrint, 1024, false, true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipts := map[string]domain.CommentPhotoReceipt{
				"photo7_17": {AccessKey: "source_key", FullSize: []domain.PhotoFingerprint{firstPrint}},
				"photo7_18": {AccessKey: "source_key"},
			}
			if tc.secondPrint != (domain.PhotoFingerprint{}) {
				receipts["photo7_18"] = domain.CommentPhotoReceipt{AccessKey: "source_key", FullSize: []domain.PhotoFingerprint{tc.secondPrint}}
			}
			ctx := WithCommentPhotoReceipts(t.Context(), receipts)
			copyPhoto := fmt.Sprintf(`{"type":"photo","photo":{"owner_id":-9,"id":30,"album_id":-8,"access_key":"copy_key","sizes":[{"width":%d,"height":512,"url":"https://cdn.userapi.com/copy"}]}}`, tc.width)
			sourcePhoto := `{"type":"photo","photo":{"owner_id":7,"id":18}}`
			if tc.wantEdit == "photo7_17_source_key,photo-9_30_copy_key" {
				sourcePhoto = `{"type":"photo","photo":{"owner_id":7,"id":17}}`
			}
			var edits, reads atomic.Int32
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/wall.getComment":
					attachments, reply := copyPhoto, 39
					if reads.Add(1) > 1 && tc.changed {
						reply = 40
					}
					if edits.Load() > 0 {
						attachments = copyPhoto + "," + sourcePhoto
						if strings.HasPrefix(tc.wantEdit, "photo7_17") {
							attachments = sourcePhoto + "," + copyPhoto
						}
					}
					writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":42,"post_id":469,"from_id":-9,"text":"caption","reply_to_comment":%d,"parents_stack":[37],"attachments":[%s]}]}}`, reply, attachments))
				case "/method/photos.getById":
					wantID := "18"
					if strings.HasPrefix(tc.wantEdit, "photo7_17") {
						wantID = "17"
					}
					if r.FormValue("photos") != "7_"+wantID+"_source_key" {
						t.Errorf("unexpected source photo request %q", r.FormValue("photos"))
					}
					if tc.unavailable {
						writeJSON(w, `{"error":{"error_code":200}}`)
					} else {
						writeJSON(w, `{"response":[{"owner_id":7,"id":`+wantID+`}]}`)
					}
				case "/method/wall.editComment":
					edits.Add(1)
					if r.FormValue("owner_id") != "-9" || r.FormValue("comment_id") != "42" ||
						r.FormValue("message") != "caption" || r.FormValue("attachments") != tc.wantEdit {
						t.Errorf("edit changed the comment or attachment order: %s", r.FormValue("attachments"))
					}
					if tc.lostReply {
						writeJSON(w, `{"response":`)
					} else {
						writeJSON(w, `{"response":1}`)
					}
				default:
					t.Errorf("unexpected VK operation %s", r.URL.Path)
				}
			})
			client.httpClient = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://cdn.userapi.com/copy" {
					t.Errorf("unexpected CDN request %q", req.URL)
				}

				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(tc.body))}, nil
			})}

			err := client.RestoreCommentAttachments(ctx, 9, 469, 42, "caption", "caption", "photo7_17", "photo7_18")

			if tc.wantEdit == "" {
				if err == nil || edits.Load() != 0 {
					t.Fatalf("unsafe edit: %v, edits=%d", err, edits.Load())
				}

				return
			}
			if (err != nil) != tc.lostReply || edits.Load() != 1 {
				t.Fatalf("restore = %v, edits=%d", err, edits.Load())
			}

			err = client.RestoreCommentAttachments(ctx, 9, 469, 42, "caption", "caption", "photo7_17", "photo7_18")
			if err != nil || edits.Load() != 1 {
				t.Fatalf("retry = %v, edits=%d", err, edits.Load())
			}
		})
	}
}
