package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestCommentSyncDefersDiscoveryAndResumesFullSweep(t *testing.T) {
	openDB := openIsolatedAuditDB(t)
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	mapping := domain.ChannelMapping{TelegramChannelID: -123, VKGroupID: 9}
	exec(`INSERT INTO posts (telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at)
		SELECT -123, id, 9, id, 'completed', NOW() FROM generate_series(1, 1018) AS id;
		INSERT INTO posts (telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at)
		VALUES (-123, 1, 10, 1, 'completed', NOW()), (-124, 1, 9, 1, 'completed', NOW()),
		       (-123, 1020, 9, NULL, 'skipped', NOW());`)
	exec(`INSERT INTO comments (post_id, telegram_message_id, text, status, retry_after, created_at)
		SELECT id, 2000, 'reply', 'failed',
		       CASE telegram_message_id WHEN 1 THEN NOW() - INTERVAL '1 hour' ELSE NOW() + INTERVAL '1 day' END, NOW()
		FROM posts WHERE telegram_channel_id = -123 AND vk_group_id = 9 AND telegram_message_id IN (1, 2)`)

	repo := repository.NewPostRepository(db)
	var historyOffsets []int
	history := &MockTGClient{GetChannelHistoryFunc: func(_ context.Context, channelID int64, minID int) ([]telegram.Message, error) {
		if channelID != mapping.TelegramChannelID {
			t.Fatalf("unexpected Telegram channel: %d", channelID)
		}
		historyOffsets = append(historyOffsets, minID)
		if len(historyOffsets) == 1 {
			return []telegram.Message{{MessageID: 1021, Text: "new post"}}, nil
		}
		return nil, nil
	}}
	importer := &MigrationService{tgClient: history, postRepo: repo, log: nopLogger{}}
	for range 2 {
		if err := importer.fetchAndStorePosts(ctx, mapping); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(historyOffsets, []int{0, 1021}) {
		t.Fatalf("history offsets: %v", historyOffsets)
	}

	blocker, err := repo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, 1021)
	if err != nil || blocker.Status != domain.StatusPending {
		t.Fatalf("history queue: post=%v error=%v", blocker, err)
	}

	var checks [][]int
	var retriedPosts []int64
	telegramClient := &MockTGClient{GetCommentThreadsFunc: func(_ context.Context, _ int64, ids []int) (map[int]telegram.CommentThread, error) {
		checks = append(checks, slices.Clone(ids))
		return nil, nil
	}}
	commentRepo := &MockCommentRepository{}
	commentRepo.LockPostFunc = func(_ context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		retriedPosts = append(retriedPosts, postID)
		return commentRepo, func() {}, nil
	}

	// Новый пул и экземпляр сервиса имитируют перезапуск с уже сохранённой очередью.
	restartedRepo := repository.NewPostRepository(openDB())
	syncer := &MigrationService{postRepo: restartedRepo, tgClient: telegramClient, commentRepo: commentRepo}
	runSync := func() {
		t.Helper()
		if err := syncer.SyncComments(ctx, mapping); err != nil {
			t.Fatal(err)
		}
	}
	runSync()
	if !slices.EqualFunc(checks, [][]int{{1}}, slices.Equal[[]int]) || len(retriedPosts) != 1 {
		t.Fatalf("while queue is pending: checks=%v, retries=%v", checks, retriedPosts)
	}
	exec(`UPDATE comments SET status = 'completed' WHERE post_id = $1`, retriedPosts[0])

	assertDeferred := func() {
		t.Helper()
		var touched int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM posts WHERE telegram_channel_id = -123 AND vk_group_id = 9
			AND telegram_message_id BETWEEN 2 AND 1018 AND (comments_checked_at IS NOT NULL OR comments_read_at IS NOT NULL)`).Scan(&touched)
		if err != nil || touched != 0 {
			t.Fatalf("deferred timestamps changed: count=%d, error=%v", touched, err)
		}
	}
	assertDeferred()
	if err := repo.MarkProcessing(ctx, blocker.ID); err != nil {
		t.Fatal(err)
	}
	runSync()
	exec(`UPDATE posts SET status = 'failed', retry_after = NOW() + INTERVAL '1 day' WHERE id = $1`, blocker.ID)
	runSync()
	if len(checks) != 1 {
		t.Fatalf("unexpected RPC while processing or blocked: %v", checks)
	}
	assertDeferred()
	for _, pair := range []domain.ChannelMapping{{TelegramChannelID: -123, VKGroupID: 10}, {TelegramChannelID: -124, VKGroupID: 9}} {
		candidates, err := restartedRepo.GetPostsForCommentCheck(ctx, pair.TelegramChannelID, pair.VKGroupID, commentCheckBatchSize)
		if err != nil || len(candidates) != 1 || candidates[0].TelegramChannelID != pair.TelegramChannelID || candidates[0].VKGroupID != pair.VKGroupID {
			t.Fatalf("pair %+v: candidates=%v, error=%v", pair, candidates, err)
		}
	}

	if err := repo.MarkCompleted(ctx, blocker.ID, 1021); err != nil {
		t.Fatal(err)
	}
	// Делаем первую проверку достаточно старой, не ожидая реального интервала.
	exec(`UPDATE posts SET comments_checked_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, retriedPosts[0])
	checks = nil
	for range (1019 + commentCheckBatchSize - 1) / commentCheckBatchSize {
		runSync()
	}
	batchCount := len(checks)
	runSync()
	if batchCount != (1019+commentCheckBatchSize-1)/commentCheckBatchSize || len(checks[0]) == 0 || checks[0][0] != 1021 || len(checks) != batchCount || len(retriedPosts) != 1 {
		t.Fatalf("full sweep: batches=%d after extra pass=%d retries=%d", batchCount, len(checks), len(retriedPosts))
	}
	var visited []int
	for _, ids := range checks {
		if len(ids) > commentCheckBatchSize {
			t.Fatalf("oversized batch: %d", len(ids))
		}
		visited = append(visited, ids...)
	}
	slices.Sort(visited)
	if len(visited) != 1019 || visited[1018] != 1021 {
		t.Fatalf("visited %d posts, expected 1019 including the final post", len(visited))
	}
	for i, id := range visited[:1018] {
		if id != i+1 {
			t.Fatalf("missing or duplicate post: expected %d, got %d", i+1, id)
		}
	}
}

func TestCommentSyncPrioritizesLatestCompletedPost(t *testing.T) {
	db := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `INSERT INTO posts
		(telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at, comments_checked_at)
		SELECT -123, id, 9, id, 'completed', NOW(), NULL FROM generate_series(1, 50) AS id;
		INSERT INTO posts (telegram_channel_id, telegram_message_id, vk_group_id, status, created_at)
		VALUES (-123, 51, 9, 'pending', NOW());
		INSERT INTO posts (telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at, comments_checked_at)
		VALUES (-123, 52, 9, 52, 'completed', NOW(), NOW() - INTERVAL '1 minute')`)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	key := NewDocumentJournal(keyPath)
	journal, err := key.lockHistorical()
	if err != nil {
		t.Fatal(err)
	}
	mapping := domain.ChannelMapping{TelegramChannelID: -123, VKGroupID: 9}
	hold := historicalEdit{Operation: "fixture", Hold: true, Reason: "unsupported", Pair: mapping}
	saveErr := journal.save(hold)
	journal.dir.Close()
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	var checked []int
	s := &MigrationService{documentJournal: key, postRepo: repository.NewPostRepository(db), tgClient: &MockTGClient{
		GetCommentThreadsFunc: func(_ context.Context, _ int64, ids []int) (map[int]telegram.CommentThread, error) {
			checked = slices.Clone(ids)
			return nil, nil
		},
	}}

	err = s.SyncComments(ctx, mapping)

	if err != nil || !slices.Equal(checked, []int{52}) {
		t.Fatalf("latest post check: ids=%v, error=%v", checked, err)
	}
}

func TestCommentSyncResumesAfterBudget(t *testing.T) {
	db := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `INSERT INTO posts
		(telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at)
		SELECT -123, id, 9, id, 'completed', NOW() FROM generate_series(1, 3) AS id`)
	if err != nil {
		t.Fatal(err)
	}
	var read, metadata []int
	s := &MigrationService{postRepo: repository.NewPostRepository(db), commentRepo: repository.NewCommentRepository(db), log: nopLogger{},
		tgClient: &MockTGClient{
			GetCommentThreadsFunc: func(_ context.Context, _ int64, ids []int) (map[int]telegram.CommentThread, error) {
				metadata = append(metadata, ids...)
				threads := make(map[int]telegram.CommentThread)
				for _, id := range ids {
					threads[id] = telegram.CommentThread{MessageID: id}
				}
				return threads, nil
			},
			GetCommentsFunc: func(readCtx context.Context, _ int64, id int) ([]telegram.Comment, error) {
				read = append(read, id)
				return nil, readCtx.Err()
			},
		}}
	mapping := domain.ChannelMapping{TelegramChannelID: -123, VKGroupID: 9}

	firstErr := s.syncComments(ctx, mapping, time.Now().Add(-time.Second))
	first := slices.Clone(read)
	nextErr := s.SyncComments(ctx, mapping)

	if firstErr != nil || nextErr != nil || !slices.Equal(first, []int{3, 2}) || !slices.Equal(read, []int{3, 2, 1}) || !slices.Equal(metadata, []int{3, 2, 1}) {
		t.Fatalf("first pass=%v (%v), both passes=%v (%v)", first, firstErr, read, nextErr)
	}
}
