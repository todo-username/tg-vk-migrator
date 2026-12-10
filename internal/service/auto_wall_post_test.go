package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

type autoWallPostFixture struct{ autoWallFixture }

func (f *autoWallPostFixture) DeleteAutoWallPostOnce(ctx context.Context, group, post int64) error {
	if group != 9 || post != 468 {
		return fmt.Errorf("unexpected deletion target %d/%d", group, post)
	}
	return f.autoWallFixture.DeleteAutoWallPostOnce(ctx, group, post)
}

func (*autoWallPostFixture) VerifyAutoWallPostVideo(context.Context, int64, int64, string) error {
	return nil
}

func (*autoWallPostFixture) SnapshotAutoWallPost(_ context.Context, group, post, video int64, _ time.Time) (string, error) {
	if group != 9 || post != 469 || video != 43 {
		return "", fmt.Errorf("unexpected mapped post %d/%d/%d", group, post, video)
	}
	return "intact-post-and-comments", nil
}

func TestAutoWallPostPairOnIsolatedPostgres(t *testing.T) {
	for _, historical := range []bool{false, true} {
		t.Run(fmt.Sprint("historical=", historical), func(t *testing.T) {
			ctx := t.Context()
			db := openIsolatedAuditDB(t)()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			const ref = "-9_43_fixture"
			mapping := domain.ChannelMapping{TelegramChannelID: 8, VKGroupID: 9}
			posts, media := repository.NewPostRepository(db), repository.NewMediaRepository(db)
			post := &domain.Post{TelegramChannelID: 8, TelegramMessageID: 40, VKGroupID: 9,
				CreatedAt: time.Unix(1, 0), Status: domain.StatusPending}
			if err := posts.CreateWithMedia(ctx, post, []*domain.Media{{TelegramFileID: "gif", TelegramMessageID: 40,
				TelegramFileType: domain.MediaTypeAnimation, Status: domain.StatusPending}}); err != nil {
				t.Fatal(err)
			}
			files, err := media.GetByPostID(ctx, post.ID)
			if err != nil || len(files) != 1 {
				t.Fatalf("медиа: %v, %v", files, err)
			}
			cfg := &config.Config{VKAutoWallCleanup: true}
			if historical {
				cfg.VKAutoWallPair = fmt.Sprintf("%d:40:469:468", files[0].ID)
			} else {
				if err := media.BeginMediaUpload(ctx, files[0].ID, "", ""); err != nil {
					t.Fatal(err)
				}
				if err := media.SaveMediaVideoReservation(ctx, files[0].ID, ref); err != nil {
					t.Fatal(err)
				}
			}
			wall := object.WallWallpost{ID: 468, OwnerID: -9, FromID: -9, Date: int(time.Now().Unix()), PostType: "post",
				PostSource:  object.WallPostSource{Type: "vk"},
				Attachments: []object.WallWallpostAttachment{{Type: "video", Video: object.VideoVideo{OwnerID: -9, ID: 43}}}}
			parent := wall
			parent.ID, parent.PostSource.Type = 469, "api"
			client := &autoWallPostFixture{autoWallFixture{wall: []object.WallWallpost{wall, parent}}}
			s := &MigrationService{postRepo: posts, commentRepo: repository.NewCommentRepository(db), cfg: cfg, vkClient: client, log: nopLogger{}}

			first := s.SyncAutoWall(ctx, mapping)
			before := client.deletes
			if err := media.MarkUploaded(ctx, files[0].ID, "video", ref); err != nil {
				t.Fatal(err)
			}
			if err := posts.MarkCompleted(ctx, post.ID, 469); err != nil {
				t.Fatal(err)
			}
			second := s.SyncAutoWall(ctx, mapping)
			third := s.SyncAutoWall(ctx, mapping)

			if first != nil || second != nil || third != nil || before != 0 || client.deletes != 1 {
				t.Fatalf("удалений %d/%d, ошибки %v/%v/%v", before, client.deletes, first, second, third)
			}
		})
	}
}
