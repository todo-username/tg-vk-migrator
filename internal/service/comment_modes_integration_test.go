package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestCommentModesAcrossRestarts(t *testing.T) {
	openDB := openIsolatedAuditDB(t)
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	mapping := domain.ChannelMapping{TelegramChannelID: -1000000000123, VKGroupID: 9}
	var postsPublished, nextComment int64
	var checked []int
	type published struct {
		text       string
		id, parent int64
	}
	comments := make(map[int64][]published)
	late := false
	bridgeAvailable := true
	rejected := false
	tg := &MockTGClient{
		LinkedDiscussionIDFunc: func(_ context.Context, channelID int64) (int64, error) {
			if channelID != mapping.TelegramChannelID {
				t.Fatalf("неожиданный канал %d", channelID)
			}

			return -1000000000456, nil
		},
		GetCommentThreadsFunc: func(_ context.Context, _ int64, ids []int) (map[int]telegram.CommentThread, error) {
			checked = append(checked, ids...)
			threads := make(map[int]telegram.CommentThread)
			for _, id := range ids {
				threads[id] = telegram.CommentThread{MessageID: id}
			}

			return threads, nil
		},
		GetCommentsFunc: func(_ context.Context, _ int64, id int) ([]telegram.Comment, error) {
			message := func(offset int, text string) telegram.Message {
				return telegram.Message{MessageID: id*100 + offset, Text: text, Date: time.Unix(int64(offset), 0)}
			}
			replies := []telegram.Comment{
				{Message: message(1, "личный"), DiscussionID: 456, Author: telegram.CommentAuthor{Name: "Личный автор", Username: "private"}},
				{Message: message(2, "сторонний"), DiscussionID: 456, SenderChannelID: 789},
				{Message: message(3, "группа @private"), DiscussionID: 456, SenderChannelID: 456, ReplyToID: id*100 + 1},
				{Message: message(4, "ответ группы"), DiscussionID: 456, SenderChannelID: 456, ReplyToID: id*100 + 3},
			}
			if id == 3 {
				replies[3].MessageID = id*100 + 7
				replies[3].SenderChannelID = 123
				replies[3].ReplyToID = id*100 + 6
				if bridgeAvailable {
					replies = append(replies, telegram.Comment{
						Message: message(6, "скрытый промежуточный текст"), DiscussionID: 456, ReplyToID: id*100 + 3,
						Author: telegram.CommentAuthor{Name: "Скрытый автор"},
					})
				}
			}
			if late {
				replies = append(replies, telegram.Comment{Message: message(5, "поздний"), DiscussionID: 456, SenderChannelID: 456})
			}

			return replies, nil
		},
	}
	vk := &MockVKClient{
		CreatePostFunc: func(_ context.Context, _ int64, text string, _ []string, _ string, _ bool) (int64, error) {
			id, err := strconv.Atoi(text)
			if err != nil {
				return 0, err
			}

			post, err := repository.NewPostRepository(db).GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, id)
			expected := []domain.CommentMode{"all", "none", "discussion"}
			if err != nil || post.CommentMode != expected[id-1] {
				t.Fatalf("пост %d перед вызовом VK: %v, %v", id, post, err)
			}

			postsPublished++

			return int64(id), nil
		},
		CreateCommentFunc: func(_ context.Context, _, postID, parent int64, text, _ string, _ ...string) (int64, error) {
			if postID == 3 && parent != 0 && !rejected {
				rejected = true

				return 0, api.ErrParam
			}

			nextComment++
			comments[postID] = append(comments[postID], published{text, nextComment, parent})

			return nextComment, nil
		},
	}
	restart := func(mode domain.CommentMode) *MigrationService {
		db := openDB()

		return &MigrationService{cfg: &config.Config{CommentMode: mode, RetryMaxAttempts: 3},
			tgClient: tg, vkClient: vk, postRepo: repository.NewPostRepository(db),
			commentRepo: repository.NewCommentRepository(db), mediaRepo: repository.NewMediaRepository(db), log: nopLogger{}}
	}

	for i, mode := range []domain.CommentMode{"all", "none", "discussion"} {
		svc := restart(mode)
		post := &domain.Post{TelegramMessageID: i + 1, TelegramChannelID: mapping.TelegramChannelID, VKGroupID: mapping.VKGroupID,
			Text: strconv.Itoa(i + 1), CreatedAt: time.Now(), Status: domain.StatusPending}
		if err := svc.postRepo.CreateWithMedia(ctx, post, nil); err != nil {
			t.Fatal(err)
		}

		err := svc.migratePost(ctx, post)
		if mode != domain.CommentModeDiscussion {
			if err != nil {
				t.Fatal(err)
			}

			continue
		}

		if !errors.Is(err, api.ErrParam) || len(comments[3]) != 1 {
			t.Fatalf("ожидалась ошибка второй публикации discussion, получено %v, комментарии %v", err, comments[3])
		}

		svc = restart(domain.CommentModeAll)
		post, err = svc.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, i+1)
		if err != nil {
			t.Fatal(err)
		}

		bridgeAvailable = false
		if err := svc.storeComments(ctx, post, []int{i + 1}, i+1); err != nil {
			t.Fatal(err)
		}
		if err := svc.migratePost(ctx, post); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO comments (post_id, telegram_message_id, text, created_at, status)
		SELECT id, 999, 'отложенный', NOW(), 'pending' FROM posts WHERE comment_mode = 'none'`); err != nil {
		t.Fatal(err)
	}

	queue, err := restart(domain.CommentModeAll).postRepo.GetNextPost(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
	if err != nil || queue != nil {
		t.Fatalf("отключённые комментарии удерживают очередь: %v, %v", queue, err)
	}

	late = true
	for _, mode := range []domain.CommentMode{"none", "all"} {
		if _, err := db.ExecContext(ctx, `UPDATE posts SET comments_checked_at = NULL, comments_read_at = NULL WHERE comment_mode <> 'none'`); err != nil {
			t.Fatal(err)
		}

		if err := restart(mode).SyncComments(ctx, mapping); err != nil {
			t.Fatal(err)
		}
	}

	a, b, c := comments[1], comments[2], comments[3]
	if postsPublished != 3 || len(a) != 5 || len(b) != 0 || len(c) != 3 || slices.Contains(checked, 2) {
		t.Fatalf("постов %d, комментарии %v, проверены %v", postsPublished, comments, checked)
	}

	var savedDiscussion, uncheckedNone int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM comments c JOIN posts p ON p.id = c.post_id WHERE p.comment_mode = 'discussion'),
		(SELECT count(*) FROM posts WHERE comment_mode = 'none' AND comments_checked_at IS NULL AND comments_read_at IS NULL)`).
		Scan(&savedDiscussion, &uncheckedNone); err != nil || savedDiscussion != 3 || uncheckedNone != 1 {
		t.Fatalf("сохранено discussion=%d, none без отметок=%d, ошибка %v", savedDiscussion, uncheckedNone, err)
	}

	if c[0].text != "группа @private" || c[0].parent != 0 || c[1].parent != c[0].id || strings.Contains(c[1].text, "Скрытый") || c[2].text != "поздний" {
		t.Fatalf("ответы в смешанной ветке: %v", c)
	}
}

func TestCommentModeUpgradeAndAllTransitions(t *testing.T) {
	db := openIsolatedAuditDB(t)()
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	migrate := func() {
		t.Helper()
		if err := repository.RunMigrations(db); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	exec(`ALTER TABLE posts DROP COLUMN comment_mode;
		ALTER TABLE comments DROP COLUMN telegram_sender_channel_id;
		INSERT INTO posts (id, telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, vk_publication_pending, created_at)
		VALUES (100, 123, 1, 9, 41, 'completed', false, NOW()), (101, 123, 2, 9, NULL, 'pending', true, NOW()),
		       (102, 123, 3, 9, NULL, 'pending', false, NOW());
		INSERT INTO comments (post_id, telegram_message_id, text, created_at, vk_comment_id, vk_comment_ids, telegram_reply_to_id, status)
		VALUES (100, 42, 'legacy', NOW(), 14, '[13,14]', 40, 'completed');
		INSERT INTO historical_link_repairs
			(version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id, state, plan)
		VALUES (1, 123, 9, 41, 14, 'done', NULL),
		       (2, 123, 9, 41, 14, 'waiting', '{"fixture":"plan"}'),
		       (3, 123, 9, 41, 14, 'quarantined', '{"fixture":"archive"}');
		INSERT INTO post_link_edits (post_id, vk_comment_id, payload) VALUES (100, 14, '{"fixture":"edit"}')`)

	migrate()

	posts := repository.NewPostRepository(db)
	read := func(id int) *domain.Post {
		t.Helper()
		post, err := posts.GetByTelegramMessage(ctx, 123, 9, id)
		if err != nil {
			t.Fatal(err)
		}

		return post
	}
	if read(1).CommentMode != "all" || read(2).CommentMode != "all" || read(3).CommentMode != "" {
		t.Fatal("режимы старых публикаций закреплены неверно")
	}

	if err := posts.StartMigration(ctx, read(2), domain.CommentModeNone); err == nil {
		t.Fatal("незавершённая публикация была захвачена снова")
	}

	if _, err := db.ExecContext(ctx, `UPDATE posts SET comment_mode = 'invalid' WHERE id = 102`); err == nil {
		t.Fatal("БД приняла неправильный режим")
	}

	modes := []domain.CommentMode{"all", "none", "discussion"}
	id := 3
	for _, from := range modes {
		for _, to := range modes {
			if from == to {
				continue
			}

			t.Run(fmt.Sprintf("%s_to_%s", from, to), func(t *testing.T) {
				makePost := func() *domain.Post {
					post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: id, Text: "initial",
						Status: domain.StatusPending, CreatedAt: time.Now()}
					id++
					if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
						t.Fatal(err)
					}

					return post
				}

				existing := makePost()
				if err := posts.StartMigration(ctx, existing, from); err != nil {
					t.Fatal(err)
				}
				if err := posts.MarkFailed(ctx, existing.ID, "retry", nil); err != nil {
					t.Fatal(err)
				}
				existing.Text = "updated"
				if err := posts.CreateWithMedia(ctx, existing, nil); err != nil {
					t.Fatal(err)
				}
				next := makePost()
				restarted := repository.NewPostRepository(db)

				if err := restarted.StartMigration(ctx, existing, to); err != nil {
					t.Fatal(err)
				}
				if err := restarted.StartMigration(ctx, next, to); err != nil {
					t.Fatal(err)
				}
				migrate()

				if old, new := read(existing.TelegramMessageID), read(next.TelegramMessageID); old.CommentMode != from ||
					new.CommentMode != to || !strings.Contains(old.Text, "updated") {
					t.Fatalf("после перезапуска: старый пост %v, новый %v", old, new)
				}
			})
		}
	}

	var historical, deferredEdits int
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM historical_link_repairs WHERE
			(version = 1 AND state = 'done' AND plan IS NULL)
			OR (version = 2 AND state = 'waiting' AND plan->>'fixture' = 'plan')
			OR (version = 3 AND state = 'quarantined' AND plan->>'fixture' = 'archive')),
		(SELECT count(*) FROM post_link_edits WHERE post_id = 100 AND vk_comment_id = 14 AND payload->>'fixture' = 'edit')`).
		Scan(&historical, &deferredEdits)
	if err != nil || historical != 3 || deferredEdits != 1 {
		t.Fatalf("исторические исправления: %d, отложенные: %d, ошибка %v", historical, deferredEdits, err)
	}

	saved, err := repository.NewCommentRepository(db).GetAllByPostID(ctx, 100)
	if err != nil || len(saved) != 1 || saved[0].TelegramReplyToID != 40 ||
		!slices.Equal(saved[0].VKCommentIDs, []int64{13, 14}) || saved[0].Status != domain.StatusCompleted {
		t.Fatalf("старый комментарий: %v, ошибка %v", saved, err)
	}
}
