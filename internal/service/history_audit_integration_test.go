package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestAuditHistoricalMigrationOnIsolatedPostgres(t *testing.T) {
	// Arrange. The snapshot contains IDs, media types and caption positions.
	// Text and attachment contents are synthetic.
	tests := []struct {
		id, captionID, threadID int
		group                   int64
		kinds, caption          string
	}{
		{id: 3, kinds: "p"},
		{id: 4, group: 13744893037764066, kinds: "pppppvvvvv", captionID: 11, caption: "Подпись на восьмом элементе"},
		{id: 718},
		{id: 719, group: 13769315315432242, kinds: "vvvvvvvvvv", captionID: 728, caption: "Подпись на последнем видео", threadID: 719},
		{id: 783, group: 13774851562527994, kinds: "vvvvvvvvvv", captionID: 789, caption: "Подпись альбома с пустой веткой", threadID: 783},
		{id: 2056, kinds: "p", captionID: 2056, caption: "Публикация без обсуждения"},
		{id: 2057, captionID: 2057, caption: "Ссылка https://example.test/preview"},
		{id: 2058, captionID: 2058, caption: "Ссылка https://example.test/refused"},
		{id: 3884, group: 14144201306735074, kinds: "pp"},
		{id: 5563, group: 14360258485939818, kinds: "ppppppppvp", captionID: 5563, caption: "Альбом на границе страниц", threadID: 5563},
	}
	socket := os.Getenv("TG_VK_TEST_POSTGRES_SOCKET")
	if socket == "" {
		t.Skip("requires temporary PostgreSQL socket in TG_VK_TEST_POSTGRES_SOCKET")
	}
	if !strings.HasPrefix(socket, filepath.Join(os.TempDir(), "tg-vk-audit-")) || filepath.Clean(socket) != socket ||
		strings.ContainsAny(socket, " \t\r\n'\\") {
		t.Fatal("expected a Unix socket directory under a tg-vk-audit-* temporary directory")
	}
	ctx := t.Context()
	dsn := fmt.Sprintf("host=%s port=5432 dbname=tg_vk_audit user=postgres sslmode=disable", socket)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	var database, addresses string
	if err := admin.QueryRowContext(ctx, "SELECT current_database(), current_setting('listen_addresses')").Scan(&database, &addresses); err != nil ||
		database != "tg_vk_audit" || addresses != "" {
		t.Fatalf("expected isolated Unix-only database, got %q with listen_addresses=%q: %v", database, addresses, err)
	}
	// Each test invocation owns its schema. All simulated restarts within
	// this invocation use it through a fresh connection pool.
	schema := "history_audit_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	openDB := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("pgx", dsn+" search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	mapping := domain.ChannelMapping{TelegramChannelID: 1975526356, VKGroupID: 98765}
	poll := &telegram.Poll{Question: "Какой вариант?", Options: []string{"Да", "Нет"}, Anonymous: true, RevotingDisabled: true, Quiz: true}
	var history []telegram.Message
	kindByID := make(map[int]string)
	photos := make(map[int][]byte)
	photoIDs := make(map[string]int)
	var wantAttachments [][]string
	for _, post := range tests {
		var attachments []string
		for i := range max(1, len(post.kinds)) {
			id := post.id + i
			msg := telegram.Message{MessageID: id, GroupedID: post.group, Date: time.Unix(int64(post.id), 0)}
			switch id {
			case 721, 722:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 11}
			case 723:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 8}
			case 724:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 718}
			case 2057:
				msg.PreviewURL = "https://example.test/preview"
				attachments = append(attachments, msg.PreviewURL)
			case 2058:
				msg.PreviewURL = "https://example.test/refused"
			case 2056:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 2000}
			}
			if id == post.captionID {
				msg.Text = post.caption
			}
			if id == 718 {
				msg.Poll = poll
				attachments = append(attachments, "poll-98765_718")
			} else if len(post.kinds) > 0 {
				kind := domain.MediaTypePhoto
				if post.kinds[i] == 'v' {
					kind = domain.MediaTypeVideo
				}
				kindByID[id] = kind
				if kind == domain.MediaTypePhoto {
					data := testPhotoJPEG(t, len(photos)+1, 4)
					photos[id], photoIDs[string(data)] = data, id
				}
				msg.Media = []telegram.Media{{MessageID: id, Type: kind}}
				attachments = append(attachments, fmt.Sprintf("%s-98765_%d", kind, id))
			}
			history = append(history, msg)
		}
		wantAttachments = append(wantAttachments, attachments)
	}
	lookupErr := errors.New("discussion lookup failed")
	repliesErr := errors.New("getReplies failed")
	var historyOffsets, threadsRead, commentPublications []int
	failLookup, failReplies := true, true
	uploads, publications := 0, 0
	var refusedPreviewGUID string
	tg := &MockTGClient{
		GetChannelHistoryFunc: func(_ context.Context, _ int64, minID int) ([]telegram.Message, error) {
			historyOffsets = append(historyOffsets, minID)
			if minID == 0 {
				return history, nil
			}
			if minID != 5572 {
				t.Fatalf("checkpoint %d, want last album member 5572", minID)
			}
			return nil, nil
		},
		GetCommentThreadsFunc: func(_ context.Context, _ int64, ids []int) (map[int]telegram.CommentThread, error) {
			for _, post := range tests {
				if post.id != ids[0] {
					continue
				}
				if len(ids) != max(1, len(post.kinds)) {
					t.Fatalf("post %d discussion lookup: %v", post.id, ids)
				}
				for i, id := range ids {
					if id != post.id+i {
						t.Fatalf("post %d discussion lookup order: %v", post.id, ids)
					}
				}
				switch post.threadID {
				case 0:
					return nil, nil
				case 719:
					if failLookup {
						failLookup = false
						return nil, lookupErr
					}
					return map[int]telegram.CommentThread{719: {MessageID: 719, ReplyCount: 3, LastReplyID: 32}}, nil
				default:
					return map[int]telegram.CommentThread{post.threadID: {MessageID: post.threadID}}, nil
				}
			}
			t.Fatalf("unexpected discussion lookup %v", ids)
			return nil, nil
		},
		GetDiscussionAlbumFunc: func(_ context.Context, channelID int64, threadID int) (telegram.DiscussionAlbum, error) {
			if channelID != mapping.TelegramChannelID || threadID != 719 {
				t.Fatalf("unexpected discussion album lookup %d/%d", channelID, threadID)
			}
			return telegram.DiscussionAlbum{DiscussionID: 42, Members: map[int]int{21: 728}}, nil
		},
		GetCommentsFunc: func(_ context.Context, _ int64, id int) ([]telegram.Comment, error) {
			threadsRead = append(threadsRead, id)
			switch id {
			case 783, 5563:
				return nil, nil
			case 719:
				if failReplies {
					failReplies = false
					return nil, repliesErr
				}
				return []telegram.Comment{
					{Message: telegram.Message{MessageID: 13, Date: time.Unix(13, 0), Text: "13"}, ReplyToID: 20, DiscussionID: 42},
					{Message: telegram.Message{MessageID: 31, Date: time.Unix(31, 0), Text: "31"}, ReplyToID: 21, DiscussionID: 42},
					{Message: telegram.Message{MessageID: 32, Date: time.Unix(32, 0), Text: "32"}, ReplyToID: 31, DiscussionID: 42},
				}, nil
			default:
				t.Fatalf("getReplies on a post without a branch: %d", id)
				return nil, nil
			}
		},
		DownloadMediaFunc: func(_ context.Context, _ int64, id, index int, _ int64) (*telegram.DownloadedFile, error) {
			if kindByID[id] == "" || index != 0 {
				t.Fatalf("unexpected download %d/%d", id, index)
			}
			data := photos[id]
			if data == nil {
				data = []byte(fmt.Sprint(id))
			}
			return &telegram.DownloadedFile{Type: kindByID[id], Data: data}, nil
		},
	}
	upload := func(kind string) func(context.Context, int64, []byte, string) (string, string, error) {
		return func(_ context.Context, groupID int64, data []byte, _ string) (string, string, error) {
			uploads++
			if kind == domain.MediaTypePhoto {
				id, ok := photoIDs[string(data)]
				if !ok {
					t.Fatal("uploaded unknown or modified JPEG")
				}
				return kind, fmt.Sprintf("-%d_%d", groupID, id), nil
			}
			return kind, fmt.Sprintf("-%d_%s", groupID, data), nil
		}
	}
	vkClient := &MockVKClient{
		CheckWallPostFunc: func(_ context.Context, groupID, postID int64) error {
			if groupID != mapping.VKGroupID || postID != 10004 && postID != 10718 {
				t.Fatalf("unexpected reply target check %d/%d", groupID, postID)
			}
			if postID == 10718 {
				return errors.New("post is unavailable in VK")
			}
			return nil
		},
		UploadPhotoFunc: upload(domain.MediaTypePhoto),
		UploadVideoFunc: upload(domain.MediaTypeVideo),
		CreatePollFunc: func(_ context.Context, groupID int64, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) (string, error) {
			if groupID != mapping.VKGroupID || question != poll.Question || !slices.Equal(options, poll.Options) || multiple || !anonymous || disableRevoting != poll.RevotingDisabled || endDate != 0 {
				t.Fatalf("unexpected poll request: %d, %q, %v, %v, %v, %v, %d", groupID, question, options, multiple, anonymous, disableRevoting, endDate)
			}
			return "poll-98765_718", nil
		},
		CreatePostFunc: func(_ context.Context, groupID int64, caption string, attachments []string, guid string, carousel bool) (int64, error) {
			if publications >= len(tests) {
				t.Fatal("unexpected repeat wall publication")
			}
			i := publications
			post, wantCaption := tests[i], tests[i].caption
			switch post.id {
			case 718:
				wantCaption = "Викторина из Telegram перенесена как обычный опрос."
			case 719:
				wantCaption += "\n\nОтвет на публикацию: https://vk.ru/wall-98765_10004\nОтвет на публикацию: https://t.me/c/1975526356/718?single"
			case 2056:
				wantCaption += "\n\nОтвет на публикацию: https://t.me/c/1975526356/2000?single"
			}
			if post.id == 2058 {
				if refusedPreviewGUID == "" {
					if !slices.Equal(attachments, []string{"https://example.test/refused"}) {
						t.Fatalf("explicit preview missing before fallback: %v", attachments)
					}
					refusedPreviewGUID = guid
					return 0, api.ErrWallLinksForbidden
				}
				if guid != refusedPreviewGUID {
					t.Fatalf("preview fallback changed the publication GUID")
				}
			}
			if groupID != mapping.VKGroupID || guid == "" || carousel || caption != wantCaption ||
				!slices.Equal(attachments, wantAttachments[i]) {
				t.Fatalf("wall post %d: caption %q, attachments %v, group %d, guid %q, carousel %v", post.id, caption, attachments, groupID, guid, carousel)
			}
			publications++
			return int64(post.id + 10000), nil
		},
		CreateCommentFunc: func(_ context.Context, groupID, postID, parentID int64, comment, guid string, _ ...string) (int64, error) {
			if groupID != mapping.VKGroupID || postID != 10719 || guid == "" {
				t.Fatalf("unexpected comment on %d/%d, guid %q", groupID, postID, guid)
			}
			order := []int{13, 31, 32}
			if len(commentPublications) >= len(order) {
				t.Fatalf("unexpected repeat comment publication %q", comment)
			}
			id := order[len(commentPublications)]
			wantBody := fmt.Sprint(id)
			var wantParent int64
			switch id {
			case 31:
				wantBody += "\n\nОтвет на элемент №10 альбома публикации: https://t.me/c/1975526356/728?single"
			case 32:
				wantBody = "→ Канал Telegram\n32"
				wantParent = 20031
			}
			if parentID != wantParent || comment != wantBody {
				t.Fatalf("comment %d: parent %d, text %q, want %d, %q", id, parentID, comment, wantParent, wantBody)
			}
			commentPublications = append(commentPublications, id)
			return int64(id + 20000), nil
		},
	}
	newService := func(db *sql.DB) *MigrationService {
		return &MigrationService{tgClient: tg, vkClient: vkClient, postRepo: repository.NewPostRepository(db),
			mediaRepo: repository.NewMediaRepository(db), commentRepo: repository.NewCommentRepository(db),
			cfg: &config.Config{BatchSize: 20, RetryMaxAttempts: 3}, log: nopLogger{}}
	}

	// Act and assert after each failure, then restart with fresh repositories and connections.
	for _, wantErr := range []error{lookupErr, repliesErr} {
		s := newService(db)
		if err := s.MigrateChannel(ctx, mapping); !errors.Is(err, wantErr) {
			t.Fatalf("MigrateChannel error = %v, want %v", err, wantErr)
		}
		post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, 719)
		if err != nil || post.Status != domain.StatusFailed || post.VKPostID != 10719 || publications != 4 || uploads != 21 {
			t.Fatalf("after %v: post %+v, publications %d, uploads %d, error %v", wantErr, post, publications, uploads, err)
		}
		_ = db.Close()
		db = openDB()
	}
	s := newService(db)
	if err := s.MigrateChannel(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	for _, want := range tests {
		post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, want.id)
		if err != nil || post.Status != domain.StatusCompleted || post.VKPostID != int64(want.id+10000) || post.MediaCount != len(want.kinds) {
			t.Fatalf("post %d did not complete as expected: %+v, %v", want.id, post, err)
		}
	}
	album, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, 719)
	if err != nil {
		t.Fatal(err)
	}
	comments, err := s.commentRepo.GetAllByPostID(ctx, album.ID)
	if err != nil || len(comments) != 3 {
		t.Fatalf("stored comments: %d, error %v", len(comments), err)
	}
	for i, id := range []int{13, 31, 32} {
		comment := comments[i]
		wantContext := ""
		if id == 31 {
			wantContext = "Ответ на элемент №10 альбома публикации: https://t.me/c/1975526356/728?single"
		}
		if comment.Text != fmt.Sprint(id) || comment.ReplyContext != wantContext ||
			comment.TelegramMessageID != id || comment.Status != domain.StatusCompleted ||
			!slices.Equal(comment.VKCommentIDs, []int64{int64(id + 20000)}) {
			t.Fatalf("stored comment %d: %+v", id, comment)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := newService(openDB()).MigrateChannel(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	if publications != len(tests) || uploads != len(kindByID) ||
		!slices.Equal(commentPublications, []int{13, 31, 32}) ||
		!slices.Equal(threadsRead, []int{719, 719, 783, 5563}) ||
		!slices.Equal(historyOffsets, []int{0, 5572, 5572, 5572}) {
		t.Fatalf("publications %d, uploads %d, comments %v, threads %v, checkpoints %v",
			publications, uploads, commentPublications, threadsRead, historyOffsets)
	}

	t.Run("persisted rejection blocks the queue before Telegram history", func(t *testing.T) {
		// Arrange
		svc := newService(openDB())
		blocked := &domain.Post{TelegramChannelID: mapping.TelegramChannelID, VKGroupID: mapping.VKGroupID,
			TelegramMessageID: 5573, CreatedAt: time.Unix(5573, 0), Status: domain.StatusFailed, MediaCount: 1}
		if err := svc.postRepo.CreateWithMedia(ctx, blocked, []*domain.Media{{
			TelegramFileID: "test:5573", TelegramMessageID: 5573, TelegramFileType: domain.MediaTypeDocument,
			Status: domain.StatusUploadTooLarge,
		}}); err != nil {
			t.Fatal(err)
		}
		before := len(historyOffsets)

		// Act
		err := newService(openDB()).MigrateChannel(ctx, mapping)

		// Assert
		var postErr *PostError
		if !errors.Is(err, vk.ErrDocumentTooLarge) || !errors.As(err, &postErr) ||
			postErr.PostID != blocked.ID || len(historyOffsets) != before || publications != len(tests) {
			t.Fatalf("blocked queue error=%v, history calls=%d, wall publications=%d", err, len(historyOffsets), publications)
		}
	})
}
