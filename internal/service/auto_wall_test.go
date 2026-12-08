package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

type autoWallFixture struct {
	MockVKClient
	wall       []object.WallWallpost
	deletes    int
	deleteErr  error
	loseVideo  bool
	removed    bool
	keepOnFail bool
}

func (f *autoWallFixture) RecentAutoWallPosts(context.Context, int64) ([]object.WallWallpost, error) {
	return f.wall, nil
}

func (f *autoWallFixture) ReadAutoWallPost(context.Context, int64, int64) (*object.WallWallpost, error) {
	if f.removed {
		return nil, nil
	}
	return &f.wall[0], nil
}

func (f *autoWallFixture) VerifyAutoWallVideo(context.Context, int64, int64, string) error {
	if f.removed && f.loseVideo {
		return errors.New("video unavailable")
	}
	return nil
}

func (f *autoWallFixture) SnapshotAutoWallComment(context.Context, int64, int64, int64, []int64) (string, error) {
	return "same-native-comment", nil
}

func (f *autoWallFixture) DeleteAutoWallPostOnce(context.Context, int64, int64) error {
	f.deletes++
	f.removed = !f.keepOnFail
	return f.deleteErr
}

func TestAutoWallCleanupOnIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name, variant, before, final string
		enabled                      bool
		deletes                      int
		firstError, restartError     bool
	}{
		{name: "disabled after fallback", before: "seen", final: "seen"},
		{name: "cleanup after fallback and restart", enabled: true, before: "seen", final: "done", deletes: 1},
		{name: "no publication", variant: "absent", enabled: true, before: "absent", final: "absent"},
		{name: "ambiguous", variant: "ambiguous", enabled: true, before: "blocked", final: "blocked"},
		{name: "mapped", variant: "mapped", enabled: true, before: "watching", final: "watching"},
		{name: "avatar", variant: "avatar", enabled: true, before: "watching", final: "watching"},
		{name: "lost delete response, already removed", variant: "unknown", enabled: true, before: "seen", final: "done", deletes: 1, firstError: true},
		{name: "lost delete response, still present", variant: "present", enabled: true, before: "seen", final: "blocked", deletes: 1, firstError: true, restartError: true},
		{name: "video lost", variant: "lost", enabled: true, before: "seen", final: "blocked", deletes: 1, firstError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			openDB := openIsolatedAuditDB(t)
			db := openDB()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			const ref = "-9_43_fixture_key"
			mapping := domain.ChannelMapping{TelegramChannelID: 8, VKGroupID: 9}
			posts := repository.NewPostRepository(db)
			post := &domain.Post{TelegramChannelID: 8, TelegramMessageID: 40, VKGroupID: 9, VKPostID: 469,
				CreatedAt: time.Unix(1, 0), Status: domain.StatusPending}
			if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
				t.Fatal(err)
			}
			if err := posts.MarkCompleted(ctx, post.ID, post.VKPostID); err != nil {
				t.Fatal(err)
			}
			repo := repository.NewCommentRepository(db)
			if err := repo.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 38,
				CreatedAt: time.Unix(2, 0), Status: domain.StatusPending}); err != nil {
				t.Fatal(err)
			}
			var commentID int64
			if err := db.QueryRowContext(ctx, "SELECT id FROM comments WHERE post_id=$1", post.ID).Scan(&commentID); err != nil {
				t.Fatal(err)
			}
			if err := repo.BeginCommentMediaUpload(ctx, commentID, "38:0"); err != nil {
				t.Fatal(err)
			}
			if err := repo.SaveCommentRoundVideoReservation(ctx, commentID, "38:0", ref); err != nil {
				t.Fatal(err)
			}
			wall := object.WallWallpost{ID: 470, OwnerID: -9, FromID: -9, Date: int(time.Now().Unix()), PostType: "post",
				PostSource:  object.WallPostSource{Type: "vk"},
				Attachments: []object.WallWallpostAttachment{{Type: "video", Video: object.VideoVideo{OwnerID: -9, ID: 43}}}}
			fixture := &autoWallFixture{wall: []object.WallWallpost{wall}}
			switch tc.variant {
			case "absent":
				fixture.wall = nil
				if _, err := db.ExecContext(ctx, "UPDATE comment_auto_wall SET reserved_at=now()-interval '6 minutes' WHERE comment_id=$1", commentID); err != nil {
					t.Fatal(err)
				}
			case "ambiguous":
				wall.ID++
				fixture.wall = append(fixture.wall, wall)
			case "mapped":
				mapped := &domain.Post{TelegramChannelID: 8, TelegramMessageID: 41, VKGroupID: 9,
					CreatedAt: time.Unix(3, 0), Status: domain.StatusPending}
				if err := posts.CreateWithMedia(ctx, mapped, nil); err != nil {
					t.Fatal(err)
				}
				if err := posts.MarkCompleted(ctx, mapped.ID, 470); err != nil {
					t.Fatal(err)
				}
			case "avatar":
				fixture.wall[0].PostType = "photo"
			case "unknown", "present":
				fixture.deleteErr = errors.New("transport response lost")
				fixture.keepOnFail = tc.variant == "present"
			case "lost":
				fixture.loseVideo = true
			}
			newService := func(db *sql.DB) *MigrationService {
				return &MigrationService{postRepo: repository.NewPostRepository(db), commentRepo: repository.NewCommentRepository(db),
					vkClient: fixture, cfg: &config.Config{VKAutoWallCleanup: tc.enabled}, log: nopLogger{}}
			}
			state := func(db *sql.DB) string {
				t.Helper()
				var value string
				if err := db.QueryRowContext(ctx, "SELECT state FROM comment_auto_wall WHERE comment_id=$1", commentID).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}

			preErr := newService(db).SyncAutoWall(ctx, mapping)
			before, deletesBefore := state(db), fixture.deletes
			if err := repo.MarkCompleted(ctx, commentID, 420, nil, []int64{420}); err != nil {
				t.Fatal(err)
			}
			first := newService(db).SyncAutoWall(ctx, mapping)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openDB()
			restart := newService(db).SyncAutoWall(ctx, mapping)
			again := newService(db).SyncAutoWall(ctx, mapping)
			after := state(db)

			if preErr != nil || before != tc.before || deletesBefore != 0 || (first != nil) != tc.firstError ||
				(restart != nil) != tc.restartError || again != nil || after != tc.final || fixture.deletes != tc.deletes {
				t.Fatalf("до переноса %s, после %s, удалений %d/%d, ошибки %v/%v/%v/%v",
					before, after, deletesBefore, fixture.deletes, preErr, first, restart, again)
			}
		})
	}
}
