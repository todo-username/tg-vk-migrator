package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func newPublicationHTTPClient(t *testing.T, handler http.HandlerFunc, log *audioUploadLog) *vk.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	original := http.DefaultTransport
	http.DefaultTransport = localVKTransport{target: target, transport: transport, shouldStall: func(string) bool { return false }}
	t.Cleanup(func() { http.DefaultTransport = original })
	return vk.NewClient(vk.StaticToken("fixture-token"), ratelimiter.New(100), log)
}

func publicationJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("encode VK fixture: %v", err)
	}
}

func publicationRepo(t *testing.T, rows []*domain.Comment) *MockCommentRepository {
	t.Helper()
	all := func(context.Context, int64) ([]*domain.Comment, error) {
		var result []*domain.Comment
		for _, row := range rows {
			copy := *row
			copy.VKCommentIDs = slices.Clone(row.VKCommentIDs)
			result = append(result, &copy)
		}
		return result, nil
	}
	repo := &MockCommentRepository{
		GetPendingByPostIDFunc: all,
		GetAllByPostIDFunc:     all,
		FindCommentParentFunc: func(_ context.Context, _ int64, source int) (int64, bool, bool, error) {
			for _, row := range rows {
				if source == row.TelegramMessageID || slices.Contains(row.TelegramAlbumIDs, source) {
					if row.Status != domain.StatusCompleted {
						return 0, true, false, nil
					}
					return row.VKCommentIDs[len(row.VKCommentIDs)-1], true, true, nil
				}
			}
			return 0, false, false, nil
		},
		BeginCommentPublicationFunc: func(_ context.Context, id int64) error {
			row := rows[id-1]
			if row.VKPublicationPending {
				return errors.New("already reserved")
			}
			row.VKPublicationPending = true
			return nil
		},
		CancelCommentPublicationFunc: func(_ context.Context, id int64) error {
			rows[id-1].VKPublicationPending = false
			return nil
		},
		SaveVKCommentIDsFunc: func(_ context.Context, id int64, ids []int64) error {
			rows[id-1].VKCommentIDs = slices.Clone(ids)
			rows[id-1].VKPublicationPending = false
			return nil
		},
		MarkCompletedFunc: func(_ context.Context, id, firstID int64, _ *domain.PostLinkEdit, ids []int64) error {
			row := rows[id-1]
			if row.VKPublicationPending || len(ids) == 0 || firstID != ids[0] || !slices.Equal(row.VKCommentIDs, ids) {
				t.Fatalf("completed before verifying and saving IDs: %+v", row)
			}
			row.Status = domain.StatusCompleted
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	return repo
}

func TestIndependentMigrationsAvoidVKGUIDReplay(t *testing.T) {
	// VK помнит успешные GUID даже после смены локальной БД и целевого поста.
	type publishedPart struct {
		id, post, reply   int64
		guid, media, text string
	}
	var mu sync.Mutex
	posts := map[string]int64{}
	comments := map[string]publishedPart{}
	byID := map[int64]publishedPart{}
	var postsTried, commentsTried []string
	var inserted []publishedPart
	reads, replays := 0, 0
	rejectedPost, rejectedComment, delayedRead := false, false, false
	var rejectedGUID string
	log := &audioUploadLog{}
	client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		number := func(key string) int64 {
			value, _ := strconv.ParseInt(r.FormValue(key), 10, 64)
			return value
		}
		response := func(data any) { publicationJSON(t, w, map[string]any{"response": data}) }
		guid := r.FormValue("guid")
		switch r.URL.Path {
		case "/method/wall.post":
			postsTried = append(postsTried, guid)
			if id, ok := posts[guid]; ok {
				replays++
				response(map[string]int64{"post_id": id})
				return
			}
			if !rejectedPost {
				rejectedPost = true
				publicationJSON(t, w, map[string]any{"error": map[string]int{"error_code": 100}})
				return
			}
			id := []int64{409, 469}[len(posts)]
			posts[guid] = id
			response(map[string]int64{"post_id": id})
		case "/method/video.get":
			var items []map[string]any
			for _, id := range strings.Split(r.FormValue("videos"), ",") {
				n, _ := strconv.ParseInt(strings.TrimPrefix(id, "-9_"), 10, 64)
				items = append(items, map[string]any{"owner_id": -9, "id": n, "player": "https://vk.example/player"})
			}
			response(map[string]any{"items": items})
		case "/method/wall.createComment":
			commentsTried = append(commentsTried, guid)
			if old, ok := comments[guid]; ok {
				replays++
				response(map[string]int64{"comment_id": old.id})
				return
			}
			part := publishedPart{id: int64(500 + len(inserted)), post: number("post_id"), reply: number("reply_to_comment"),
				guid: guid, media: r.FormValue("attachments"), text: r.FormValue("message")}
			if part.post == 469 && len(inserted) == 10 && !rejectedComment {
				rejectedComment = true
				rejectedGUID = guid
				publicationJSON(t, w, map[string]any{"error": map[string]any{
					"error_code": 100, "error_msg": "invalid attachments https://example.test/secret?access_key=hidden",
				}})
				return
			}
			if part.reply != 0 && byID[part.reply].post != part.post {
				t.Errorf("reply points outside post: %+v", part)
			}
			inserted = append(inserted, part)
			comments[guid], byID[part.id] = part, part
			response(map[string]int64{"comment_id": part.id})
		case "/method/wall.getComment":
			reads++
			id := number("comment_id")
			if !delayedRead {
				delayedRead = true
				response(map[string]any{"items": []int{}})
				return
			}
			item := byID[id]
			response(map[string]any{"items": []map[string]any{{
				"id": id, "post_id": item.post, "owner_id": -9, "attachments": publicationAttachments(t, item.media),
			}}})
		default:
			t.Errorf("unexpected API request, including repeated upload: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}, log)
	for run := 0; run < 2; run++ {
		dbState := &roundPostSQL{t: t, guid: fmt.Sprintf("%032x", run+1)}
		db := sql.OpenDB(roundPostConnector{conn: dbState})
		t.Cleanup(func() { _ = db.Close() })
		var rows []*domain.Comment
		video := 100 * (run + 1)
		for index, count := range []int{3, 5, 1, 5} {
			var media []string
			for range count {
				video++
				media = append(media, fmt.Sprintf("video-9_%d", video))
			}
			row := &domain.Comment{ID: int64(index + 1), TelegramMessageID: 22 + index, TelegramMediaThreadID: 109,
				TelegramHeader: "Max", VKAttachment: strings.Join(media, ","),
				VKPublicationGUID: fmt.Sprintf("00000000-0000-4000-8000-%012x", 4*run+index)}
			if index == 1 {
				row.TelegramReplyToID = 22
				row.TelegramHeader = "Ivan → Max"
			}
			rows = append(rows, row)
		}
		repo := publicationRepo(t, rows)
		newService := func() *MigrationService {
			return &MigrationService{tgClient: &MockTGClient{}, vkClient: client, mediaRepo: &postMediaState{
				media: domain.Media{Status: domain.StatusCompleted, VKAttachmentType: "video", VKAttachmentID: fmt.Sprintf("-9_%d", video+1)},
			}, postRepo: repository.NewPostRepository(db), commentRepo: repo,
				cfg: &config.Config{CommentMode: domain.CommentModeAll, RetryMaxAttempts: 2}, log: log}
		}
		post := domain.Post{ID: 14, TelegramChannelID: -1001, TelegramMessageID: 109, VKGroupID: 9, MediaCount: 1}
		err := newService().migratePost(t.Context(), &post)
		if !errors.Is(err, api.ErrParam) || dbState.pending {
			t.Fatalf("run %d: expected confirmed rejection, got %v", run, err)
		}
		if run == 1 && (!slices.Equal(rows[0].VKCommentIDs, []int64{509}) || rows[0].Status == domain.StatusCompleted) {
			t.Fatalf("lost or prematurely completed first part: %+v", rows[0])
		}
		post.VKPostID = dbState.vkPostID
		if err := newService().migratePost(t.Context(), &post); err != nil {
			t.Fatalf("resume run %d: %v", run, err)
		}
		for i, row := range rows {
			if row.Status != domain.StatusCompleted || row.VKPublicationPending || len(row.VKCommentIDs) != []int{2, 3, 1, 3}[i] {
				t.Fatalf("run %d group %d: %+v", run, i, row)
			}
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(postsTried) != 3 || postsTried[0] != postsTried[1] || postsTried[1] == postsTried[2] ||
		len(inserted) != 18 || len(commentsTried) != 19 || len(comments) != 18 || reads != 20 || replays != 0 ||
		rejectedGUID == "" || commentsTried[10] != rejectedGUID || commentsTried[11] != rejectedGUID {
		t.Fatalf("posts=%v comments=%v inserted=%d reads=%d replays=%d", postsTried, commentsTried, len(inserted), reads, replays)
	}
	for i, parts := range [][]publishedPart{inserted[:9], inserted[9:]} {
		mediaCount := 0
		for j, part := range parts {
			mediaCount += len(strings.Split(part.media, ","))
			wantReply, wantText := int64(0), "Max"
			if j >= 2 && j <= 4 {
				wantReply, wantText = parts[1].id, "Ivan → Max"
			}
			if part.post != []int64{409, 469}[i] || part.reply != wantReply || part.text != wantText {
				t.Fatalf("part = %+v, want reply=%d text=%q", part, wantReply, wantText)
			}
		}
		if mediaCount != 14 {
			t.Fatalf("migration %d: attachments = %d", i, mediaCount)
		}
	}
	diagnostics := log.messages.String()
	if strings.Contains(diagnostics, "example.test") || strings.Contains(diagnostics, "fixture-token") ||
		strings.Contains(diagnostics, "access_key=hidden") || !strings.Contains(diagnostics, "VK mentioned attachments") {
		t.Fatalf("unsafe or incomplete diagnostics: %q", diagnostics)
	}
}

func publicationAttachments(t *testing.T, media string) []map[string]any {
	t.Helper()
	var result []map[string]any
	for _, attachment := range strings.Split(media, ",") {
		if attachment == "" {
			continue
		}
		start := strings.IndexAny(attachment, "-0123456789")
		if start < 0 {
			t.Errorf("malformed fixture attachment %q", attachment)
			continue
		}
		kind := attachment[:start]
		tokens := strings.Split(attachment[start:], "_")
		owner, ownerErr := strconv.Atoi(tokens[0])
		id, idErr := strconv.Atoi(tokens[1])
		if ownerErr != nil || idErr != nil {
			t.Errorf("malformed fixture attachment %q", attachment)
		}
		result = append(result, map[string]any{"type": kind, kind: map[string]int{"owner_id": owner, "id": id}})
	}
	return result
}

func TestUnverifiedVKCommentNeverBecomesCompleted(t *testing.T) {
	for _, tc := range []struct {
		name, readResponse, want string
		reads                    int
		keepPending, noReceipt   bool
	}{
		{"foreign post", `{"response":{"items":[{"id":420,"post_id":409}]}}`, "post_id=409", 2, false, false},
		{"deleted", `{"response":{"items":[{"id":420,"deleted":1}]}}`, "is deleted", 2, false, false},
		{"not found", `{"error":{"error_code":104}}`, "not found", 3, false, false},
		{"transient", `{"error":{"error_code":10}}`, "VK API error 10", 3, false, false},
		{"unknown write", "", "no published comment ID", 0, true, true},
		{"empty read", `{"response":{"items":[]}}`, "not visible", 3, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			writes, reads := 0, 0
			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/method/wall.createComment":
					writes++
					if tc.noReceipt {
						fmt.Fprint(w, `{"response":{}}`)
						return
					}
					fmt.Fprint(w, `{"response":{"comment_id":420}}`)
				case "/method/wall.getComment":
					reads++
					if r.FormValue("comment_id") != "420" || r.FormValue("owner_id") != "-9" {
						t.Error("verification targeted the wrong object")
					}
					fmt.Fprint(w, tc.readResponse)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			row := &domain.Comment{ID: 1, TelegramMessageID: 160, Text: "caption"}
			repo := publicationRepo(t, []*domain.Comment{row})
			post := &domain.Post{ID: 14, VKGroupID: 9, VKPostID: 469}
			newService := func() *MigrationService {
				return &MigrationService{vkClient: client, commentRepo: repo, cfg: &config.Config{RetryMaxAttempts: 2}, log: log}
			}

			err := newService().migrateComments(t.Context(), post, 469, false, false)
			resumed := newService().migrateComments(t.Context(), post, 469, false, false)

			mu.Lock()
			defer mu.Unlock()
			var ids []int64
			if !tc.keepPending {
				ids = []int64{420}
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || resumed == nil ||
				row.VKPublicationPending != tc.keepPending || row.Status == domain.StatusCompleted || !slices.Equal(row.VKCommentIDs, ids) || writes != 1 || reads != tc.reads {
				t.Fatalf("err=%v resumed=%v state=%+v writes=%d reads=%d", err, resumed, row, writes, reads)
			}
		})
	}
}

func TestCommentPublicationGUIDSeparatesTargetAndDatabaseIdentity(t *testing.T) {
	comment := &domain.Comment{ID: 16, VKPublicationGUID: "f4f3d09e-1f24-414e-9f31-faa001ac9a15"}
	copy := *comment
	independent := *comment
	independent.VKPublicationGUID = "d7a82ff7-add5-48a5-bb8b-0998d5096970"

	first := commentPublicationGUID(9, 409, comment)

	if first != commentPublicationGUID(9, 409, &copy) ||
		first == commentPublicationGUID(9, 469, &copy) ||
		first == commentPublicationGUID(9, 409, &independent) {
		t.Fatal("comment GUID is unstable or shared by different publication operations")
	}
}
