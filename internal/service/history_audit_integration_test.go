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
	// Синтетические идентификаторы сохраняют порядок, связи и позиции подписей исходного сценария.
	tests := []struct {
		id, captionID, threadID int
		group                   int64
		kinds, caption          string
	}{
		{id: 103, kinds: "p", captionID: 103, caption: "https://t.me/fixture_channel/111?single https://t.me/unmapped_channel/111?single"},
		{id: 104, group: 13000000000000101, kinds: "pppppvvvvv", captionID: 111, caption: "Подпись на восьмом элементе"},
		{id: 1718},
		{id: 1719, group: 13000000000000102, kinds: "vvvvvvvvvv", captionID: 1728, caption: "Подпись на последнем видео", threadID: 1719},
		{id: 1783, group: 13000000000000103, kinds: "vvvvvvvvvv", captionID: 1789, caption: "Подпись альбома с пустой веткой", threadID: 1783},
		{id: 3056, kinds: "p", captionID: 3056, caption: "Публикация без обсуждения"},
		{id: 3057, captionID: 3057, caption: "Ссылка https://example.test/preview"},
		{id: 3058, captionID: 3058, caption: "Ссылка https://example.test/refused"},
		{id: 4884, group: 13000000000000104, kinds: "pp"},
		{id: 6563, group: 13000000000000105, kinds: "ppppppppvp", captionID: 6563, caption: "Альбом на границе страниц", threadID: 6563},
	}
	ctx := t.Context()
	openDB := openIsolatedAuditDB(t)
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	mapping := domain.ChannelMapping{TelegramChannelID: 1800123401, VKGroupID: 98765}
	poll := &telegram.Poll{Question: "Какой вариант?", Options: []string{"Да", "Нет"}, Anonymous: true, RevotingDisabled: true, Quiz: true}
	var history []telegram.Message
	kindByID := make(map[int]string)
	photos := make(map[int][]byte)
	photoIDs := make(map[string]int)
	videos := make(map[int][]byte)
	videoIDs := make(map[string]int)
	var wantAttachments [][]string
	for _, post := range tests {
		var attachments []string
		for i := range max(1, len(post.kinds)) {
			id := post.id + i
			msg := telegram.Message{MessageID: id, GroupedID: post.group, Date: time.Unix(int64(post.id), 0)}
			switch id {
			case 1721, 1722:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 111}
			case 1723:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 108}
			case 1724:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 1718}
			case 3057:
				msg.PreviewURL = "https://example.test/preview"
				attachments = append(attachments, msg.PreviewURL)
			case 3058:
				msg.PreviewURL = "https://example.test/refused"
			case 103:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 1718}
			case 3056:
				msg.ChannelReply = domain.TelegramMessageRef{ChannelID: mapping.TelegramChannelID, MessageID: 3000}
			}
			if id == post.captionID {
				msg.Text = post.caption
			}
			if id == 1718 {
				msg.Poll = poll
				attachments = append(attachments, "poll-98765_1718")
			} else if len(post.kinds) > 0 {
				kind := domain.MediaTypePhoto
				if post.kinds[i] == 'v' {
					kind = domain.MediaTypeVideo
				}
				kindByID[id] = kind
				if kind == domain.MediaTypePhoto {
					data := testPhotoJPEG(t, len(photos)+1, 4)
					photos[id], photoIDs[string(data)] = data, id
				} else {
					data := uploadVideoFixture(t, "-metadata", fmt.Sprintf("title=%d", id))
					videos[id], videoIDs[string(data)] = data, id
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
	const pendingReply = "\n\nОтвет на публикацию: https://t.me/c/1800123401/1718?single"
	var linkEdits int
	tg := &MockTGClient{
		ChannelHasUsernameFunc: func(channelID int64, username string) bool {
			return channelID == mapping.TelegramChannelID && username == "fixture_channel"
		},
		GetChannelHistoryFunc: func(_ context.Context, _ int64, minID int) ([]telegram.Message, error) {
			historyOffsets = append(historyOffsets, minID)
			if minID == 0 {
				return history, nil
			}
			if minID != 6572 {
				t.Fatalf("checkpoint %d, want last album member 6572", minID)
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
				case 1719:
					if failLookup {
						failLookup = false
						return nil, lookupErr
					}
					return map[int]telegram.CommentThread{1719: {MessageID: 1719, ReplyCount: 3, LastReplyID: 132}}, nil
				default:
					return map[int]telegram.CommentThread{post.threadID: {MessageID: post.threadID}}, nil
				}
			}
			t.Fatalf("unexpected discussion lookup %v", ids)
			return nil, nil
		},
		GetDiscussionAlbumFunc: func(_ context.Context, channelID int64, threadID int) (telegram.DiscussionAlbum, error) {
			if channelID != mapping.TelegramChannelID || threadID != 1719 {
				t.Fatalf("unexpected discussion album lookup %d/%d", channelID, threadID)
			}
			return telegram.DiscussionAlbum{DiscussionID: 42, Members: map[int]int{121: 1728}}, nil
		},
		GetCommentsFunc: func(_ context.Context, _ int64, id int) ([]telegram.Comment, error) {
			threadsRead = append(threadsRead, id)
			switch id {
			case 1783, 6563:
				return nil, nil
			case 1719:
				if failReplies {
					failReplies = false
					return nil, repliesErr
				}
				return []telegram.Comment{
					{Message: telegram.Message{MessageID: 113, Date: time.Unix(113, 0), Text: "113"}, ReplyToID: 120, DiscussionID: 42},
					{Message: telegram.Message{MessageID: 131, Date: time.Unix(131, 0), Text: "131"}, ReplyToID: 121, DiscussionID: 42},
					{Message: telegram.Message{MessageID: 132, Date: time.Unix(132, 0), Text: "132"}, ReplyToID: 131, DiscussionID: 42},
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
				data = videos[id]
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
			id, ok := videoIDs[string(data)]
			if !ok {
				t.Fatal("uploaded unknown or modified video")
			}

			return kind, fmt.Sprintf("-%d_%d", groupID, id), nil
		}
	}
	vkClient := &MockVKClient{
		CheckWallPostFunc: func(_ context.Context, groupID, postID int64) error {
			if groupID != mapping.VKGroupID || postID != 10104 && postID != 11718 && postID != 11719 {
				t.Fatalf("unexpected reply target check %d/%d", groupID, postID)
			}
			if postID == 11718 {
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
			return "poll-98765_1718", nil
		},
		CreatePostFunc: func(_ context.Context, groupID int64, caption string, attachments []string, guid string, carousel bool) (int64, error) {
			if publications >= len(tests) {
				t.Fatal("unexpected repeat wall publication")
			}
			i := publications
			post, wantCaption := tests[i], tests[i].caption
			switch post.id {
			case 103:
				wantCaption = "https://t.me/fixture_channel/111?single @unmapped_channel" + pendingReply
			case 1718:
				wantCaption = "Опрос"
			case 1719:
				wantCaption += "\n\nОтвет на публикацию: https://vk.ru/wall-98765_10104\nОтвет на публикацию: https://t.me/c/1800123401/1718?single"
			case 3056:
				wantCaption += "\n\nОтвет на публикацию: https://t.me/c/1800123401/3000?single"
			}
			if post.id == 3058 {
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
		EditPostTextFunc: func(_ context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error {
			want := "https://vk.ru/wall-98765_10104 @unmapped_channel" + pendingReply
			if groupID != mapping.VKGroupID || postID != 10103 || text != want || carousel || !slices.Equal(attachments, wantAttachments[0]) {
				t.Fatalf("unexpected deferred edit of %d/%d: %q, attachments %v, carousel %v", groupID, postID, text, attachments, carousel)
			}
			linkEdits++
			return nil
		},
		CreateCommentFunc: func(_ context.Context, groupID, postID, parentID int64, comment, guid string, _ ...string) (int64, error) {
			if groupID != mapping.VKGroupID || postID != 11719 || guid == "" {
				t.Fatalf("unexpected comment on %d/%d, guid %q", groupID, postID, guid)
			}
			order := []int{113, 131, 132}
			if len(commentPublications) >= len(order) {
				t.Fatalf("unexpected repeat comment publication %q", comment)
			}
			id := order[len(commentPublications)]
			wantBody := fmt.Sprint(id)
			var wantParent int64
			switch id {
			case 131:
				wantBody += "\n\nОтвет на элемент №10 альбома публикации: https://vk.ru/wall-98765_11719"
			case 132:
				wantBody = "→ Канал\n132"
				wantParent = 20131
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
			cfg: &config.Config{CommentMode: domain.CommentModeAll, BatchSize: 20, RetryMaxAttempts: 3}, log: nopLogger{}}
	}

	for _, wantErr := range []error{lookupErr, repliesErr} {
		s := newService(db)
		if err := s.MigrateChannel(ctx, mapping); !errors.Is(err, wantErr) {
			t.Fatalf("MigrateChannel error = %v, want %v", err, wantErr)
		}
		post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, 1719)
		if err != nil || post.Status != domain.StatusFailed || post.VKPostID != 11719 || publications != 4 || uploads != 21 {
			t.Fatalf("after %v: post %+v, publications %d, uploads %d, error %v", wantErr, post, publications, uploads, err)
		}
		_ = db.Close()
		db = openDB()
	}
	s := newService(db)
	if err := s.MigrateChannel(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncPostLinks(ctx, mapping); err != nil || linkEdits != 1 {
		t.Fatalf("deferred edits = %d, error %v", linkEdits, err)
	}
	for _, want := range tests {
		post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, want.id)
		if err != nil || post.Status != domain.StatusCompleted || post.VKPostID != int64(want.id+10000) || post.MediaCount != len(want.kinds) {
			t.Fatalf("post %d did not complete as expected: %+v, %v", want.id, post, err)
		}
	}
	album, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, 1719)
	if err != nil {
		t.Fatal(err)
	}
	comments, err := s.commentRepo.GetAllByPostID(ctx, album.ID)
	if err != nil || len(comments) != 3 {
		t.Fatalf("stored comments: %d, error %v", len(comments), err)
	}
	for i, id := range []int{113, 131, 132} {
		comment := comments[i]
		wantContext := ""
		if id == 131 {
			wantContext = "Ответ на элемент №10 альбома публикации: https://t.me/c/1800123401/1728?single"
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
		!slices.Equal(commentPublications, []int{113, 131, 132}) ||
		!slices.Equal(threadsRead, []int{1719, 1719, 1783, 6563}) ||
		!slices.Equal(historyOffsets, []int{0, 6572, 6572, 6572}) {
		t.Fatalf("publications %d, uploads %d, comments %v, threads %v, checkpoints %v",
			publications, uploads, commentPublications, threadsRead, historyOffsets)
	}

	t.Run("persisted rejection blocks the queue before Telegram history", func(t *testing.T) {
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

		err := newService(openDB()).MigrateChannel(ctx, mapping)

		var postErr *PostError
		if !errors.Is(err, vk.ErrDocumentTooLarge) || !errors.As(err, &postErr) ||
			postErr.PostID != blocked.ID || len(historyOffsets) != before || publications != len(tests) {
			t.Fatalf("blocked queue error=%v, history calls=%d, wall publications=%d", err, len(historyOffsets), publications)
		}
	})
}

func openIsolatedAuditDB(t *testing.T) func() *sql.DB {
	t.Helper()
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
	// У каждого запуска теста своя схема.
	// Каждый имитируемый перезапуск подключается к ней через новый пул.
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
	return openDB
}
