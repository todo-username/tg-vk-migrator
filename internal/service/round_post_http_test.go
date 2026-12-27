package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type roundPostConnector struct {
	driver.Connector
	conn *roundPostSQL
}

func (c roundPostConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }

type roundPostSQL struct {
	driver.Conn
	t           *testing.T
	vkPostID    int64
	guid        string
	pending     bool
	cancelError error
	completed   bool
	commentMode string
}

func (*roundPostSQL) Close() error { return nil }

func (c *roundPostSQL) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.Contains(query, "SET status = 'failed'"):
	case strings.Contains(query, "SET vk_publication_pending = FALSE"):
		if c.cancelError != nil {
			return nil, c.cancelError
		}
		c.pending = false
	case strings.Contains(query, "SET status = 'completed'"):
		if args[0].Value != c.vkPostID {
			c.t.Fatalf("completed the wrong post: %v", args)
		}
		c.completed = true
	default:
		c.t.Fatalf("unexpected SQL: %s", query)
	}
	return driver.RowsAffected(1), nil
}

func (c *roundPostSQL) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "RETURNING comment_mode") {
		if c.pending {
			return &roundPostRow{}, nil
		}
		if c.commentMode == "" {
			c.commentMode = args[1].Value.(string)
		}

		return &roundPostRow{value: c.commentMode}, nil
	}

	if strings.Contains(query, "SET vk_publication_pending = TRUE") {
		if c.vkPostID != 0 || c.pending {
			c.t.Fatal("already published or pending post reserved a second time")
		}
		c.pending = true
		return &roundPostRow{value: c.guid}, nil
	}
	if !strings.Contains(query, "SET vk_post_id = $2") || c.vkPostID != 0 {
		c.t.Fatalf("unexpected post publication save: %s, %v", query, args)
	}
	c.vkPostID = args[1].Value.(int64)
	c.pending = false
	return &roundPostRow{value: args[0].Value}, nil
}

type roundPostRow struct{ value driver.Value }

func (*roundPostRow) Columns() []string { return []string{"id"} }
func (*roundPostRow) Close() error      { return nil }
func (r *roundPostRow) Next(values []driver.Value) error {
	if r.value == nil {
		return io.EOF
	}
	values[0], r.value = r.value, nil
	return nil
}

func TestSavedClipWaitsForPlaybackBeforePublishing(t *testing.T) {
	const receipt = "-9_42_fixture"
	database := &roundPostSQL{t: t, guid: "d68bebd0de574e759eaa816456abb89d"}
	db := sql.OpenDB(roundPostConnector{conn: database})
	defer db.Close()
	media := &postMediaState{media: domain.Media{
		ID: 1, TelegramMessageID: 22, TelegramFileType: domain.MediaTypeVideo,
		VKAttachmentType: domain.MediaTypeVideo, VKAttachmentID: receipt, Status: domain.StatusCompleted,
	}}
	wallPosts := 0
	client := &wallVideoCheckFixture{result: errors.Join(vk.ErrWallVideoUnverified, context.DeadlineExceeded)}
	client.CreatePostFunc = func(_ context.Context, groupID int64, _ string, attachments []string, guid string, _ bool) (int64, error) {
		wallPosts++
		if groupID != 9 || len(attachments) != 1 || attachments[0] != "video"+receipt || guid != database.guid {
			t.Fatal("publication lost its saved attachment or GUID")
		}

		return 390, nil
	}
	client.UploadVideoFunc = func(context.Context, int64, []byte, string) (string, string, error) {
		t.Fatal("saved clip was uploaded again")

		return "", "", nil
	}
	svc := &MigrationService{vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
		cfg: &config.Config{CommentMode: domain.CommentModeNone}, log: nopLogger{}}
	post := domain.Post{ID: 7, TelegramMessageID: 22, VKGroupID: 9, MediaCount: 1}

	err := svc.migratePost(t.Context(), &post)

	if !errors.Is(err, vk.ErrWallVideoUnverified) || wallPosts != 0 || database.pending || database.vkPostID != 0 ||
		media.pending || media.media.VKAttachmentID != receipt {
		t.Fatalf("unverified clip changed publication or media state: err=%v wall posts=%d", err, wallPosts)
	}

	client.result = nil
	err = svc.migratePost(t.Context(), &post)

	if err != nil || wallPosts != 1 || database.pending || !database.completed || database.vkPostID != 390 ||
		media.pending || media.media.VKAttachmentID != receipt {
		t.Fatalf("retry did not publish once with the saved media: err=%v wall posts=%d", err, wallPosts)
	}
}

func TestSavedClipConfirmationAuthorizesOnlyCurrentAttachment(t *testing.T) {
	const photo = "photo-9_41"
	const video = "video-9_42_fixture"
	for _, tc := range []struct {
		name        string
		attachments []string
		check       error
		want        error
	}{
		{"exact receipt", []string{photo, video}, vk.ErrWallVideoUnverified, nil},
		{"different position", []string{video, photo}, vk.ErrWallVideoUnverified, vk.ErrWallVideoUnverified},
		{"different video", []string{photo, "video-9_43_fixture"}, vk.ErrWallVideoUnverified, vk.ErrWallVideoUnverified},
		{"different key", []string{photo, "video-9_42_other"}, vk.ErrWallVideoUnverified, vk.ErrWallVideoUnverified},
		{"restricted", []string{photo, video}, vk.ErrWallVideoRestricted, vk.ErrWallVideoRestricted},
		{"deleted", []string{photo, video}, vk.ErrWallVideoDeleted, vk.ErrWallVideoDeleted},
		{"processing", []string{photo, video}, vk.ErrWallVideoProcessing, vk.ErrWallVideoProcessing},
		{"missing", []string{photo, video}, vk.ErrWallVideoMissing, vk.ErrWallVideoMissing},
		{"failed request", []string{photo, video}, context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := &roundPostSQL{t: t, guid: "d68bebd0de574e759eaa816456abb89d"}
			db := sql.OpenDB(roundPostConnector{conn: database})
			defer db.Close()
			media := &albumMediaState{slots: []postMediaState{
				{media: domain.Media{VKAttachmentType: "photo", VKAttachmentID: "-9_41", Status: domain.StatusCompleted}},
				{media: domain.Media{VKAttachmentType: "video", VKAttachmentID: "-9_42_fixture", Status: domain.StatusCompleted, VKPlaybackConfirmed: true}},
			}}
			wallPosts := 0
			client := &wallVideoCheckFixture{result: tc.check}
			client.CreatePostFunc = func(_ context.Context, groupID int64, _ string, attachments []string, guid string, _ bool) (int64, error) {
				wallPosts++
				if groupID != 9 || strings.Join(attachments, ",") != photo+","+video || guid != database.guid {
					t.Fatal("publication changed its target, attachment order, key or GUID")
				}

				return 390, nil
			}
			svc := &MigrationService{vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db)}

			id, rejected, err := svc.submitWallPost(t.Context(), &domain.Post{ID: 7, VKGroupID: 9}, "caption", tc.attachments)

			if !errors.Is(err, tc.want) || rejected || client.checks != 1 {
				t.Fatalf("unexpected result: VK post ID=%d, error=%v, checks=%d", id, err, client.checks)
			}
			if tc.want == nil && (id != 390 || wallPosts != 1 || !database.pending) ||
				tc.want != nil && (id != 0 || wallPosts != 0 || database.pending) {
				t.Fatalf("unexpected publication state: VK post ID=%d, wall posts=%d, pending=%t", id, wallPosts, database.pending)
			}
		})
	}
}

func TestSavedClipConfirmationResumesWithoutUploadingAgain(t *testing.T) {
	const receipt = "-9_42_fixture"
	database := &roundPostSQL{t: t, guid: "d68bebd0de574e759eaa816456abb89d"}
	db := sql.OpenDB(roundPostConnector{conn: database})
	defer db.Close()
	media := &postMediaState{media: domain.Media{
		ID: 1, TelegramMessageID: 22, TelegramFileType: domain.MediaTypeVideo, VKAttachmentType: domain.MediaTypeVideo,
		VKAttachmentID: receipt, Status: domain.StatusCompleted, VKPlaybackConfirmed: true,
	}}
	wallPosts := 0
	client := &wallVideoCheckFixture{result: vk.ErrWallVideoDeleted}
	client.CreatePostFunc = func(_ context.Context, groupID int64, _ string, attachments []string, guid string, _ bool) (int64, error) {
		wallPosts++
		if groupID != 9 || strings.Join(attachments, ",") != "video"+receipt || guid != database.guid {
			t.Fatal("publication lost its saved attachment or GUID")
		}

		return 390, nil
	}
	tg := &MockTGClient{PostMediaDownloaderFunc: func(int64, []int) func(context.Context, int, int, int64) (*telegram.DownloadedFile, error) {
		t.Fatal("migration tried to download a confirmed attachment again")

		return nil
	}}
	svc := &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
		cfg: &config.Config{CommentMode: domain.CommentModeNone}, log: nopLogger{}}
	post := domain.Post{ID: 7, TelegramMessageID: 22, VKGroupID: 9, MediaCount: 1}

	err := svc.migratePost(t.Context(), &post)

	if !errors.Is(err, vk.ErrWallVideoDeleted) || wallPosts != 0 || database.pending || client.checks != 1 {
		t.Fatalf("deleted video reached publication: error=%v, wall posts=%d, checks=%d", err, wallPosts, client.checks)
	}
	client.result = vk.ErrWallVideoUnverified

	err = svc.migratePost(t.Context(), &post)

	if err != nil || wallPosts != 1 || !database.completed || database.pending || post.VKPostID != 390 || client.checks != 2 ||
		media.pending || media.media.VKAttachmentID != receipt {
		t.Fatalf("confirmed clip did not resume: error=%v, wall posts=%d, checks=%d, VK post ID=%d", err, wallPosts, client.checks, post.VKPostID)
	}

	err = svc.migratePost(t.Context(), &post)

	if err != nil || wallPosts != 1 || client.checks != 2 {
		t.Fatalf("completed post was submitted again: error=%v, wall posts=%d, checks=%d", err, wallPosts, client.checks)
	}
}

func TestMigrateRoundVideoPostPublishesOnce(t *testing.T) {
	payload := uploadVideoFixture(t)
	var saves, transfers, wallPosts, automaticPosts atomic.Int32
	var suppressWallPost atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/video.save":
			saves.Add(1)
			suppressWallPost.Store(r.FormValue("wallpost") == "0")
			if r.FormValue("group_id") != "9" {
				t.Error("unexpected video owner")
			}
			fmt.Fprint(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload","owner_id":-9,"video_id":203,"access_key":"round_key"}}`, r.Host))
		case "/upload":
			transfers.Add(1)
			if !suppressWallPost.Load() {
				automaticPosts.Add(1)
			}
			file, header, err := r.FormFile("video_file")
			if err != nil {
				t.Errorf("missing video_file: %v", err)
			} else {
				defer file.Close()
				if header.Filename != "round.mp4" {
					t.Errorf("filename = %q", header.Filename)
				}
			}
			fmt.Fprint(w, `{"video_id":203}`)
		case "/method/video.get":
			fmt.Fprint(w, `{"response":{"items":[{"owner_id":-9,"id":203,"player":"https://vk.example/player"}]}}`)
		case "/method/wall.post":
			wallPosts.Add(1)
			if r.FormValue("attachments") != "video-9_203_round_key" || r.FormValue("owner_id") != "-9" || r.FormValue("guid") != "d68bebd0de574e759eaa816456abb89d" {
				t.Error("wall.post lost video identity or access key")
			}
			fmt.Fprint(w, `{"response":{"post_id":390}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	original := http.DefaultTransport
	http.DefaultTransport = localVKTransport{target: target, transport: transport, shouldStall: func(string) bool { return false }}
	defer func() { http.DefaultTransport = original }()

	log := &audioUploadLog{}
	client := vk.NewClient(vk.StaticToken("fixture-token"), ratelimiter.New(100), log)
	database := &roundPostSQL{t: t, guid: "d68bebd0de574e759eaa816456abb89d"}
	db := sql.OpenDB(roundPostConnector{conn: database})
	defer db.Close()
	media := &postMediaState{media: domain.Media{ID: 1, TelegramMessageID: 22, TelegramFileType: domain.MediaTypeVideo}}
	downloads, discussionReads := 0, 0
	tg := &MockTGClient{
		DownloadMediaFunc: func(_ context.Context, _ int64, sourceID, _ int, _ int64) (*telegram.DownloadedFile, error) {
			downloads++
			if sourceID != 22 {
				t.Fatalf("unexpected Telegram video source %d", sourceID)
			}
			return &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "round.mp4", Data: payload}, nil
		},
		GetCommentThreadsFunc: func(context.Context, int64, []int) (map[int]telegram.CommentThread, error) {
			discussionReads++
			if discussionReads == 1 {
				return nil, errors.New("discussion temporarily unavailable")
			}
			return nil, nil
		},
	}
	repo := &MockCommentRepository{}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	newService := func() *MigrationService {
		return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: media, postRepo: repository.NewPostRepository(db),
			commentRepo: repo, cfg: &config.Config{CommentMode: domain.CommentModeAll}, log: log}
	}
	post := domain.Post{ID: 7, TelegramMessageID: 22, VKGroupID: 9, MediaCount: 1}
	first := post

	err = newService().migratePost(t.Context(), &first)
	if err == nil || !strings.Contains(err.Error(), "discussion temporarily unavailable") || database.vkPostID != 390 {
		t.Fatalf("first run: err=%v saved VK post=%d", err, database.vkPostID)
	}
	post.VKPostID = database.vkPostID
	err = newService().migratePost(t.Context(), &post)

	if err != nil || !database.completed || downloads != 1 || discussionReads != 2 || saves.Load() != 1 ||
		transfers.Load() != 1 || wallPosts.Load() != 1 || automaticPosts.Load() != 0 ||
		media.media.VKAttachmentID != "-9_203_round_key" || strings.Contains(log.messages.String(), "round_key") {
		t.Fatalf("resumed post: err=%v completed=%t downloads=%d discussions=%d saves=%d transfers=%d wall posts=%d simulated automatic posts=%d",
			err, database.completed, downloads, discussionReads, saves.Load(), transfers.Load(), wallPosts.Load(), automaticPosts.Load())
	}

	// Завершённый пост может снова попасть в очередь, если для него появились незавершённые комментарии.
	post.Status = domain.StatusCompleted
	if err := newService().migratePost(t.Context(), &post); err != nil {
		t.Fatalf("completed post: %v", err)
	}
	if downloads != 1 || discussionReads != 3 || saves.Load() != 1 || transfers.Load() != 1 || wallPosts.Load() != 1 || automaticPosts.Load() != 0 {
		t.Fatalf("completed post was processed again: downloads=%d discussions=%d saves=%d transfers=%d wall posts=%d automatic posts=%d",
			downloads, discussionReads, saves.Load(), transfers.Load(), wallPosts.Load(), automaticPosts.Load())
	}
}
