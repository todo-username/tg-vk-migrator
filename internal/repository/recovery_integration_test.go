package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/telegram-vk-migrator/internal/domain"
)

func TestRecoveryOnIsolatedPostgres(t *testing.T) {
	socket := os.Getenv("TG_VK_TEST_POSTGRES_SOCKET")
	if socket == "" {
		t.Skip("requires temporary PostgreSQL socket in TG_VK_TEST_POSTGRES_SOCKET")
	}
	if !strings.HasPrefix(socket, filepath.Join(os.TempDir(), "tg-vk-audit-")) || filepath.Clean(socket) != socket || strings.ContainsAny(socket, " \t\r\n'\\") {
		t.Fatal("expected a Unix socket directory under a tg-vk-audit-* temporary directory")
	}
	db, err := sql.Open("pgx", fmt.Sprintf("host=%s dbname=tg_vk_audit user=postgres sslmode=disable", socket))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(8)
	var database, listenAddresses string
	if err := db.QueryRowContext(t.Context(), "SELECT current_database(), current_setting('listen_addresses')").Scan(&database, &listenAddresses); err != nil {
		t.Fatal(err)
	}
	if database != "tg_vk_audit" || listenAddresses != "" {
		t.Fatalf("expected isolated Unix-only test database, got %q with listen_addresses=%q", database, listenAddresses)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	postRepo := NewPostRepository(db)
	var postID int64
	if err := db.QueryRowContext(ctx, `
  INSERT INTO posts (telegram_channel_id,telegram_message_id,vk_group_id,status,created_at)
  VALUES (-123,10,9,'processing',now()) RETURNING id`).Scan(&postID); err != nil {
		t.Fatal(err)
	}

	t.Run("publication keys survive schema upgrade and repository restart", func(t *testing.T) {
		// Recreate the absence of the columns on this isolated database.
		if _, err := db.ExecContext(ctx, `ALTER TABLE posts DROP COLUMN vk_publication_guid;
			ALTER TABLE comments DROP COLUMN vk_publication_guid`); err != nil {
			t.Fatal(err)
		}
		if err := RunMigrations(db); err != nil {
			t.Fatal(err)
		}
		legacy, err := postRepo.BeginPostPublication(ctx, postID)
		if err != nil || legacy != fmt.Sprintf("tg%x_9", postID) {
			t.Fatalf("legacy GUID = %q, err = %v", legacy, err)
		}
		if _, err := NewPostRepository(db).BeginPostPublication(ctx, postID); err == nil {
			t.Fatal("unresolved legacy publication reserved again")
		}
		if err := postRepo.CancelPostPublication(ctx, postID); err != nil {
			t.Fatal(err)
		}
		createGeneration := func(messageID int) string {
			t.Helper()
			var id int64
			if err := db.QueryRowContext(ctx, `INSERT INTO posts (id,telegram_channel_id,telegram_message_id,vk_group_id,status,created_at)
				VALUES (990,-123,$1,9,'processing',now()) RETURNING id`, messageID).Scan(&id); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := db.ExecContext(ctx, "DELETE FROM posts WHERE id = $1", id); err != nil {
					t.Error(err)
				}
			}()
			guid, err := postRepo.BeginPostPublication(ctx, id)
			if err != nil || len(guid) != 32 {
				t.Fatalf("new GUID = %q, err = %v", guid, err)
			}
			if err := postRepo.CancelPostPublication(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err := RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			retry, err := NewPostRepository(db).BeginPostPublication(ctx, id)
			if err != nil || retry != guid {
				t.Fatalf("restart GUID = %q, want %q, err = %v", retry, guid, err)
			}
			return guid
		}
		if first, second := createGeneration(990), createGeneration(990); first == second {
			t.Fatal("independent rows with the same internal ID shared a GUID")
		}
	})

	t.Run("enrich saved GIF receipt without reopening upload", func(t *testing.T) {
		media := NewMediaRepository(db)
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO media
			(post_id, telegram_file_id, telegram_file_type, vk_attachment_type, vk_attachment_id, status)
			VALUES ($1, 'saved-wall-gif', 'animation', 'doc', '-9_42', 'completed') RETURNING id`, postID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := media.BeginMediaUpload(ctx, id, "doc", "-9_42"); err != nil {
			t.Fatal(err)
		}
		if err := media.SaveDocumentAccessKey(ctx, id, "-9_42", "-9_42_key"); err == nil {
			t.Fatal("overwrote a pending media operation")
		}
		if err := media.CancelMediaUpload(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := media.SaveDocumentAccessKey(ctx, id, "-9_42", "-9_42_key"); err != nil {
			t.Fatal(err)
		}
		if err := media.SaveDocumentAccessKey(ctx, id, "-9_42", "-9_42_stale"); err == nil {
			t.Fatal("overwrote a changed document receipt")
		}
		rows, err := NewMediaRepository(db).GetByPostID(ctx, postID)
		if err != nil || len(rows) != 1 || rows[0].VKAttachmentID != "-9_42_key" ||
			rows[0].VKUploadPending || rows[0].Status != domain.StatusCompleted {
			t.Fatalf("reloaded media=%+v err=%v", rows, err)
		}
	})

	t.Run("concurrent poll reservation and saved ID", func(t *testing.T) {
		results := make(chan error, 2)
		var workers sync.WaitGroup
		for i := 0; i < 2; i++ {
			workers.Go(func() { _, err := postRepo.BeginPoll(ctx, postID); results <- err })
		}
		workers.Wait()
		close(results)
		claimed := 0
		for err := range results {
			if err == nil {
				claimed++
			}
		}
		if claimed != 1 {
			t.Fatalf("claimed %d times", claimed)
		}
		if err := postRepo.SavePoll(ctx, postID, "poll-9_42"); err != nil {
			t.Fatal(err)
		}
		got, err := NewPostRepository(db).BeginPoll(ctx, postID)
		if err != nil || got != "poll-9_42" {
			t.Fatalf("poll=%q error=%v", got, err)
		}
	})

	t.Run("a saved poll remains bound to the imported question", func(t *testing.T) {
		post := &domain.Post{TelegramChannelID: -123, VKGroupID: 9, TelegramMessageID: 20,
			Poll: &domain.Poll{Question: "original", EndDate: 2100000000}, HasPoll: true, CreatedAt: time.Now(), Status: domain.StatusPending}
		if err := postRepo.CreateWithMedia(ctx, post, nil); err != nil {
			t.Fatal(err)
		}
		if err := postRepo.MarkProcessing(ctx, post.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := postRepo.BeginPoll(ctx, post.ID); err != nil {
			t.Fatal(err)
		}
		if err := postRepo.SavePoll(ctx, post.ID, "poll-9_43"); err != nil {
			t.Fatal(err)
		}
		if err := postRepo.MarkFailed(ctx, post.ID, "wall unavailable", nil); err != nil {
			t.Fatal(err)
		}
		post.Poll.Question = "edited"
		if err := postRepo.CreateWithMedia(ctx, post, nil); err != nil {
			t.Fatal(err)
		}
		stored, err := postRepo.GetByTelegramMessage(ctx, -123, 9, 20)
		if err != nil || stored.Poll == nil || stored.Poll.Question != "original" ||
			stored.Poll.EndDate != 2100000000 || stored.VKPollAttachment != "poll-9_43" {
			t.Fatalf("stored post=%+v error=%v", stored, err)
		}
		id, err := postRepo.BeginPoll(ctx, post.ID)
		if err != nil || id != "poll-9_43" {
			t.Fatalf("poll=%q error=%v", id, err)
		}
	})

	t.Run("persist comment header separately for publication and repair", func(t *testing.T) {
		comments := NewCommentRepository(db)
		source := &domain.Comment{
			PostID: postID, TelegramMessageID: 901, TelegramReplyToID: 10,
			TelegramHeader: "Alex (@alex) → Max (@max)", Text: "caption", CreatedAt: time.Now(), Status: domain.StatusPending,
		}
		if err := comments.Create(ctx, source); err != nil {
			t.Fatal(err)
		}
		source.TelegramHeader = "Alex (@alex) → Max"
		if err := comments.Create(ctx, source); err != nil {
			t.Fatal(err)
		}
		pending, err := comments.GetPendingByPostID(ctx, postID)
		if err != nil {
			t.Fatal(err)
		}
		var saved *domain.Comment
		for _, comment := range pending {
			if comment.TelegramMessageID == 901 {
				saved = comment
				break
			}
		}
		if saved == nil || saved.VKPublicationGUID == "" || saved.TelegramHeader != source.TelegramHeader || saved.Text != source.Text || saved.TelegramReplyToID != 10 {
			t.Fatalf("stored comment = %+v", saved)
		}
		if err := comments.SaveAttachment(ctx, saved.ID, "video-9_901"); err != nil {
			t.Fatal(err)
		}
		if err := comments.MarkCompleted(ctx, saved.ID, 901, nil, []int64{901}); err != nil {
			t.Fatal(err)
		}
		got, err := comments.GetPublishedCommentWithAttachment(ctx, postID, 901, "video")
		if err != nil || got == nil || got.VKPublicationGUID != saved.VKPublicationGUID || got.TelegramHeader != source.TelegramHeader || got.Text != source.Text ||
			got.TelegramReplyToID != 10 || got.VKCommentID != 901 {
			t.Fatalf("repair load = %+v, error = %v", got, err)
		}
	})

	t.Run("audio caption classification survives repository restart", func(t *testing.T) {
		const original = "Listen here: https://song.link/track"
		repo := NewCommentRepository(db)
		source := &domain.Comment{PostID: postID, TelegramMessageID: 941, TelegramMediaThreadID: 15,
			Text: original, TelegramHeader: "Alex (@alex)", CreatedAt: time.Now(), Status: domain.StatusPending}
		if err := repo.Create(ctx, source); err != nil {
			t.Fatal(err)
		}
		load := func() *domain.Comment {
			t.Helper()
			rows, err := NewCommentRepository(db).GetAllByPostID(ctx, postID)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.TelegramMessageID == source.TelegramMessageID {
					return row
				}
			}
			t.Fatal("audio comment not stored")
			return nil
		}
		legacy := load()
		if legacy.TelegramAudioOnly != nil {
			t.Fatalf("unclassified source received a default: %+v", legacy)
		}
		if err := repo.SaveAttachment(ctx, legacy.ID, "video-9_42_key"); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveAudioOnly(ctx, legacy.ID, true); err != nil {
			t.Fatal(err)
		}
		classified := load()
		if classified.TelegramAudioOnly == nil || !*classified.TelegramAudioOnly ||
			classified.Text != original || classified.TelegramHeader != source.TelegramHeader {
			t.Fatalf("classification changed source content: %+v", classified)
		}
		if err := repo.MarkCompleted(ctx, legacy.ID, 941, nil, []int64{941}); err != nil {
			t.Fatal(err)
		}
		mixed := false
		source.TelegramAudioOnly = &mixed
		source.Text = "changed"
		if err := repo.Create(ctx, source); err != nil {
			t.Fatal(err)
		}
		current := load()
		if current.Status != domain.StatusCompleted || current.TelegramAudioOnly == nil ||
			!*current.TelegramAudioOnly || current.Text != original || current.VKCommentID != 941 {
			t.Fatalf("rediscovery changed a published comment: %+v", current)
		}
	})

	t.Run("video receipt and historical repair survive repository restart", func(t *testing.T) {
		const attachment = "video-9_43_fixture_key"
		mapping := domain.ChannelMapping{TelegramChannelID: -123, VKGroupID: 9}
		var videoPostID int64
		if err := db.QueryRowContext(ctx, `
            INSERT INTO posts (telegram_channel_id, telegram_message_id, vk_group_id, vk_post_id, status, created_at)
            VALUES (-123, 942, 9, 553, 'completed', now()) RETURNING id`).Scan(&videoPostID); err != nil {
			t.Fatal(err)
		}
		repo := NewCommentRepository(db)
		var id int64
		if err := db.QueryRowContext(ctx, `
            INSERT INTO comments (post_id, telegram_message_id, created_at, status, text, telegram_header)
            VALUES ($1, 942, now(), 'pending', 'caption', 'Author (@author)') RETURNING id`, videoPostID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveAttachment(ctx, id, attachment); err != nil {
			t.Fatal(err)
		}
		if err := repo.BeginCommentPublication(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveVKCommentIDs(ctx, id, []int64{944}); err != nil {
			t.Fatal(err)
		}
		repo = NewCommentRepository(db)
		pending, err := repo.GetPendingByPostID(ctx, videoPostID)
		if err != nil || len(pending) != 1 || pending[0].VKAttachment != attachment || pending[0].VKPublicationPending ||
			len(pending[0].VKCommentIDs) != 1 || pending[0].VKCommentIDs[0] != 944 {
			t.Fatalf("unverified publication receipt after reopen: %+v, %v", pending, err)
		}

		// Recreate a historical row already marked complete while its native video is pending.
		edit := &domain.PostLinkEdit{
			OriginalText: "Author (@author)\ncaption", SentText: "Author (@author)\ncaption\nhttps://vk.ru/" + attachment,
			VideoAttachments: []string{attachment},
		}
		if err := repo.MarkCompleted(ctx, id, 944, edit, []int64{944}); err != nil {
			t.Fatal(err)
		}
		postRepo := NewPostRepository(db)
		edits, err := postRepo.PendingLinkEdits(ctx, mapping)
		if err != nil || len(edits) != 1 || len(edits[0].VideoAttachments) != 1 || edits[0].VideoAttachments[0] != attachment {
			t.Fatalf("historical recovery after reopen: %+v, %v", edits, err)
		}
		assertParent := func(wantComplete bool) {
			t.Helper()
			vkID, found, complete, err := repo.FindCommentParent(ctx, videoPostID, 942)
			if err != nil || !found || vkID != 944 || complete != wantComplete {
				t.Fatalf("parent id=%d found=%t complete=%t error=%v", vkID, found, complete, err)
			}
		}
		assertParent(false)
		if err := postRepo.RecordLinkEdit(ctx, edits[0], true); err != nil {
			t.Fatal(err)
		}
		assertParent(false)
		if err := postRepo.RecordLinkEdit(ctx, edits[0], false); err != nil {
			t.Fatal(err)
		}
		assertParent(true)

		if _, err := db.ExecContext(ctx, `
            UPDATE comments SET vk_video_recovery_checked = false, vk_attachment = 'video-9_43'
            WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		legacy, err := postRepo.LegacyCommentVideos(ctx, mapping)
		if err != nil || len(legacy) != 1 || legacy[0].VKCommentID != 944 || legacy[0].Text != "caption" || legacy[0].TelegramHeader != "Author (@author)" {
			t.Fatalf("legacy video recovery candidate: %+v, %v", legacy, err)
		}
	})

	t.Run("photo receipts coexist with legacy slots", func(t *testing.T) {
		repo := NewCommentRepository(db)
		var id int64
		if err := db.QueryRowContext(ctx, `
			INSERT INTO comments (post_id, telegram_message_id, created_at, status, text, vk_media_uploads)
			VALUES ($1, 960, now(), 'pending', 'photo album', '{"960:0":"photo7_17"}')
			RETURNING id`, postID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if receipts, err := repo.CommentPhotoReceipts(ctx, id); err != nil || len(receipts) != 0 {
			t.Fatalf("legacy receipts length=%d error=%v", len(receipts), err)
		}
		if err := repo.BeginCommentMediaUpload(ctx, id, "961:0"); err != nil {
			t.Fatal(err)
		}
		if err := repo.CheckCommentMediaUploads(ctx, id); !errors.Is(err, ErrVKUploadPending) {
			t.Fatalf("unsaved upload=%v", err)
		}
		want := domain.CommentPhotoReceipt{AccessKey: "fixture", Upload: domain.PhotoFingerprint{FileSHA256: "upload"},
			Renditions: []domain.PhotoFingerprint{{FileSHA256: "file", RasterV1: "rgba"}}}
		for i := 0; i < 2; i++ {
			if err := repo.SaveCommentPhotoUpload(ctx, id, "961:0", "photo7_18", want); err != nil {
				t.Fatal(err)
			}
		}
		repo = NewCommentRepository(db)
		for slot, expected := range map[string]string{"960:0": "photo7_17", "961:0": "photo7_18"} {
			if got, err := repo.CommentMediaUpload(ctx, id, slot); err != nil || got != expected {
				t.Fatalf("slot %s = %q, error=%v", slot, got, err)
			}
		}
		receipts, err := repo.CommentPhotoReceipts(ctx, id)
		got := receipts["photo7_18"]
		if err != nil || len(receipts) != 1 || got.AccessKey != want.AccessKey || got.Upload != want.Upload ||
			!slices.Equal(got.Renditions, want.Renditions) {
			t.Fatalf("photo receipt did not survive reload: %v", err)
		}
		if err := repo.CheckCommentMediaUploads(ctx, id); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("lookup album comment by member and acquire advisory lock", func(t *testing.T) {
		comments := NewCommentRepository(db)
		var commentID int64
		if err := db.QueryRowContext(ctx, `
   INSERT INTO comments (post_id,telegram_message_id,created_at,status,text,vk_comment_id,vk_comment_ids,telegram_album_ids,vk_attachment)
   VALUES ($1,11,now(),'completed','caption',40,'[40,41]','[11,12,13]','photo-9_7,photo-9_8,video-9_9') RETURNING id`, postID).Scan(&commentID); err != nil {
			t.Fatal(err)
		}
		row, err := comments.GetPublishedCommentWithAttachment(ctx, postID, 13, "video")
		if err != nil || row == nil || row.ID != commentID || len(row.TelegramAlbumIDs) != 3 {
			t.Fatalf("album=%+v error=%v", row, err)
		}
		_, unlock, err := comments.LockPost(ctx, postID)
		if err != nil {
			t.Fatal(err)
		}
		lockCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		_, otherUnlock, blockedErr := comments.LockPost(lockCtx, postID)
		if otherUnlock != nil {
			otherUnlock()
		}
		unlock()
		if blockedErr == nil {
			t.Fatal("second connection acquired the same advisory lock")
		}
		retryCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, release, err := comments.LockPost(retryCtx, postID)
		if err != nil {
			t.Fatal(err)
		}
		release()
	})

	t.Run("upload preflight finds only unresolved publication slots", func(t *testing.T) {
		comments := NewCommentRepository(db)
		var id int64
		if err := db.QueryRowContext(ctx, `
			INSERT INTO comments (post_id, telegram_message_id, created_at, status, text, vk_media_uploads, vk_comment_ids)
			VALUES ($1, 38, now(), 'failed', '', '{"37:0":"photo-9_11","38:0":null,"repair:38:1":null}', '[41]')
			RETURNING id`, postID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := comments.CheckCommentMediaUploads(ctx, id); !errors.Is(err, ErrVKUploadPending) || !strings.Contains(err.Error(), "38:0") {
			t.Fatalf("blocked slot = %v", err)
		}
		if err := comments.CancelCommentMediaUpload(ctx, id, "38:0"); err != nil {
			t.Fatal(err)
		}
		if err := comments.CheckCommentMediaUploads(ctx, id); err != nil {
			t.Fatal(err)
		}
		attachment, err := comments.CommentMediaUpload(ctx, id, "37:0")
		if err != nil || attachment != "photo-9_11" {
			t.Fatalf("prior attachment = %q, err=%v", attachment, err)
		}
		if _, err := comments.CommentMediaUpload(ctx, id, "repair:38:1"); !errors.Is(err, ErrVKUploadPending) {
			t.Fatalf("repair slot = %v", err)
		}
		var preserved bool
		if err := db.QueryRowContext(ctx, "SELECT vk_comment_ids = '[41]'::jsonb FROM comments WHERE id = $1", id).Scan(&preserved); err != nil || !preserved {
			t.Fatalf("prior VK comment ID preserved=%t, err=%v", preserved, err)
		}
	})

	t.Run("blocked upload leaves post retry counter unchanged", func(t *testing.T) {
		if err := postRepo.MarkUploadBlocked(ctx, postID, "unresolved upload"); err != nil {
			t.Fatal(err)
		}
		var status string
		var retries int
		if err := db.QueryRowContext(ctx, "SELECT status, COALESCE(retry_count, 0) FROM posts WHERE id = $1", postID).Scan(&status, &retries); err != nil || status != "failed" || retries != 0 {
			t.Fatalf("status=%q retries=%d err=%v", status, retries, err)
		}
	})

	t.Run("story claim checks upload state", func(t *testing.T) {
		stories := NewStoryRepository(db)
		if _, claimed, err := stories.Claim(ctx, -123, 9, 20); err != nil || !claimed {
			t.Fatalf("first claim=%t, err=%v", claimed, err)
		}
		if err := stories.BeginStoryUpload(ctx, -123, 9, 20); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "UPDATE stories SET next_attempt_at = now() WHERE telegram_channel_id = -123 AND vk_group_id = 9 AND telegram_story_id = 20"); err != nil {
			t.Fatal(err)
		}
		if _, claimed, err := stories.Claim(ctx, -123, 9, 20); claimed || !errors.Is(err, ErrVKUploadPending) {
			t.Fatalf("restarted claim=%t, err=%v", claimed, err)
		}
	})

	t.Run("avatar pending survives repository restart", func(t *testing.T) {
		avatars := NewAvatarRepository(db)
		if err := avatars.BeginAvatarUpload(ctx, "group", 9, 12, 54); err != nil {
			t.Fatal(err)
		}
		restarted := NewAvatarRepository(db)
		if err := restarted.BeginAvatarUpload(ctx, "group", 9, 12, 54); err == nil {
			t.Fatal("reclaimed unresolved avatar")
		}
		if err := avatars.Save(ctx, "group", 9, 12, 54); err != nil {
			t.Fatal(err)
		}
		got, err := restarted.IsCurrent(ctx, "group", 9, 12, 54)
		if err != nil || !got {
			t.Fatalf("current=%t error=%v", got, err)
		}
		if err := restarted.BeginAvatarUpload(ctx, "group", 9, 12, 55); err != nil {
			t.Fatal(err)
		}
	})
}
