package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

const autoWallWindow = 5 * time.Minute

type autoWallClient interface {
	RecentAutoWallPosts(context.Context, int64) ([]object.WallWallpost, error)
	ReadAutoWallPost(context.Context, int64, int64) (*object.WallWallpost, error)
	VerifyAutoWallVideo(context.Context, int64, int64, string) error
	SnapshotAutoWallComment(context.Context, int64, int64, int64, []int64) (string, error)
	DeleteAutoWallPostOnce(context.Context, int64, int64) error
}

func (s *MigrationService) SyncAutoWall(ctx context.Context, mapping domain.ChannelMapping) error {
	client, ok := s.vkClient.(autoWallClient)
	if !ok {
		return nil
	}

	if blocked, err := s.postRepo.HasPendingDocumentSave(ctx, mapping.TelegramChannelID, mapping.VKGroupID); err != nil || blocked {
		return err
	}

	group := mapping.VKGroupID
	cleanup := s.cfg.VKAutoWallCleanup
	if pair := s.cfg.VKAutoWallPair; pair != "" {
		parts := strings.Split(pair, ":")
		if len(parts) != 4 {
			return errors.New("VK_AUTO_WALL_PAIR requires media_id:telegram_message_id:vk_post_id:extra_vk_post_id")
		}

		var ids [4]int64
		for i, part := range parts {
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				return errors.New("invalid VK_AUTO_WALL_PAIR identifier")
			}
			ids[i] = id
		}

		if ids[2] == ids[3] {
			return errors.New("VK_AUTO_WALL_PAIR must identify distinct wall posts")
		}

		if err := s.postRepo.RegisterAutoWallPair(ctx, mapping, ids[0], ids[1], ids[2], ids[3]); err != nil {
			return err
		}
	}

	videos, err := s.postRepo.AutoWallVideos(ctx, mapping, cleanup)
	if err != nil {
		return err
	}

	var wall []object.WallWallpost
	var wallRead, wallAvailable bool
	var result error
	for _, v := range videos {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}

		parts := strings.SplitN(v.Video, "_", 3)
		if len(parts) < 2 || parts[0] != strconv.FormatInt(-group, 10) {
			continue
		}

		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || id <= 0 {
			continue
		}

		if !v.Manual && (v.State == "watching" || cleanup && v.State == "seen") {
			if !wallRead {
				wallRead = true
				wall, err = client.RecentAutoWallPosts(ctx, group)
				wallAvailable = err == nil

				result = errors.Join(result, err)
			}

			if !wallAvailable {
				continue
			}
		}

		if v.State == "watching" {
			if v.Manual {
				post, err := client.ReadAutoWallPost(ctx, group, v.WallID)
				if err != nil {
					result = errors.Join(result, err)
					continue
				}

				if post == nil || !eligibleAutoWall(*post, group, id, v) {
					result = errors.Join(result, s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", ""))
					continue
				}

				result = errors.Join(result, s.detectAutoWall(ctx, group, id, v, []object.WallWallpost{*post}))
				continue
			}

			result = errors.Join(result, s.detectAutoWall(ctx, group, id, v, wall))
			// Повторное чтение рабочего состояния на следующем проходе.
			continue
		}

		if cleanup {
			if v.State == "seen" && !v.Manual {
				match, unique := autoWallMatch(v, group, id, wall)
				if !unique || match == nil || int64(match.ID) != v.WallID || !autoWallCovered(v, wall) {
					result = errors.Join(result, s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", ""))
					continue
				}
			}

			result = errors.Join(result, s.cleanAutoWall(ctx, client, group, id, v))
		}
	}

	return result
}

func autoWallTime(v repository.AutoWallVideo, post object.WallWallpost) bool {
	at := time.Unix(int64(post.Date), 0)

	return !at.Before(v.ReservedAt.Add(-15*time.Second)) && !at.After(v.ReservedAt.Add(autoWallWindow))
}

func autoWallHasVideo(post object.WallWallpost, group, id int64) bool {
	for _, a := range post.Attachments {
		if a.Type == "video" && int64(a.Video.OwnerID) == -group && int64(a.Video.ID) == id {
			return true
		}
	}

	return false
}

func eligibleAutoWall(post object.WallWallpost, group, id int64, v repository.AutoWallVideo) bool {
	return post.ID > 0 && int64(post.ID) != v.ParentID &&
		int64(post.OwnerID) == -group && int64(post.FromID) == -group &&
		post.PostType == "post" && post.PostSource.Type == "vk" && post.Text == "" &&
		!bool(post.IsDeleted) && !bool(post.IsPinned) && post.Edited == 0 &&
		len(post.CopyHistory) == 0 && len(post.Attachments) == 1 &&
		post.Comments.Count == 0 && post.Likes.Count == 0 && post.Reposts.Count == 0 &&
		autoWallHasVideo(post, group, id) && autoWallTime(v, post)
}

func autoWallMatch(v repository.AutoWallVideo, group, id int64, wall []object.WallWallpost) (*object.WallWallpost, bool) {
	var match *object.WallWallpost
	for _, post := range wall {
		if v.MediaID != 0 && (int64(post.ID) == v.ParentID || post.PostSource.Type != "vk") ||
			!autoWallTime(v, post) || !autoWallHasVideo(post, group, id) {
			continue
		}

		if match != nil {
			return nil, false
		}
		match = &post
	}

	return match, true
}

func autoWallCovered(v repository.AutoWallVideo, wall []object.WallWallpost) bool {
	if len(wall) < 100 {
		return true
	}

	for _, post := range wall {
		if !bool(post.IsPinned) && time.Unix(int64(post.Date), 0).Before(v.ReservedAt.Add(-15*time.Second)) {
			return true
		}
	}

	return false
}

func (s *MigrationService) detectAutoWall(ctx context.Context, group, id int64, v repository.AutoWallVideo, wall []object.WallWallpost) error {
	match, unique := autoWallMatch(v, group, id, wall)
	if !unique {
		s.log.Warn("Ambiguous VK auto wall posts", "comment_id", v.CommentID, "video_id", id)

		return s.postRepo.SetAutoWallState(ctx, v, 0, "blocked", "")
	}

	if match == nil {
		if autoWallCovered(v, wall) && time.Since(v.ReservedAt) > autoWallWindow+30*time.Second {
			return s.postRepo.SetAutoWallState(ctx, v, 0, "absent", "")
		}

		return nil
	}

	if !eligibleAutoWall(*match, group, id, v) {
		return nil
	}

	wallID := int64(match.ID)
	mapped, err := s.postRepo.HasWallMapping(ctx, group, wallID)
	if err != nil || mapped {
		return err
	}

	if err := s.postRepo.SetAutoWallState(ctx, v, wallID, "seen", ""); err != nil {
		return err
	}

	s.log.Warn("Unexpected VK auto wall post", "vk_group_id", group, "vk_post_id", wallID, "video_id", id, "comment_id", v.CommentID)

	return nil
}

func (s *MigrationService) cleanAutoWall(ctx context.Context, client autoWallClient, group, id int64, v repository.AutoWallVideo) error {
	if !v.Completed || v.MediaID == 0 && len(v.VKCommentIDs) == 0 || v.ParentID <= 0 || v.WallID <= 0 {
		return nil
	}

	_, unlock, err := s.commentRepo.LockPost(ctx, v.PostID)
	if err != nil {
		return err
	}

	defer unlock()

	verifyVideo := client.VerifyAutoWallVideo
	snapshotTarget := func(_ time.Time) (string, error) {
		return client.SnapshotAutoWallComment(ctx, group, v.ParentID, id, v.VKCommentIDs)
	}
	if v.MediaID != 0 {
		postClient, ok := client.(interface {
			VerifyAutoWallPostVideo(context.Context, int64, int64, string) error
			SnapshotAutoWallPost(context.Context, int64, int64, int64, time.Time) (string, error)
		})
		if !ok {
			return nil
		}

		verifyVideo = postClient.VerifyAutoWallPostVideo
		snapshotTarget = func(after time.Time) (string, error) {
			return postClient.SnapshotAutoWallPost(ctx, group, v.ParentID, id, after)
		}
	}

	snapshot := v.Snapshot
	if v.State == "seen" {
		if err := verifyVideo(ctx, group, id, v.Video); err != nil {
			return err
		}

		post, err := client.ReadAutoWallPost(ctx, group, v.WallID)
		if err != nil {
			return err
		}

		if post == nil || !eligibleAutoWall(*post, group, id, v) {
			return s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot)
		}

		snapshot, err = snapshotTarget(time.Unix(int64(post.Date), 0))
		if err != nil || snapshot == "" {
			return err
		}

		if v.MediaID != 0 {
			fresh, err := client.ReadAutoWallPost(ctx, group, v.WallID)
			if err != nil {
				return err
			}

			if fresh == nil || fresh.Date != post.Date || !eligibleAutoWall(*fresh, group, id, v) {
				return s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot)
			}
		}

		mapped, err := s.postRepo.HasWallMapping(ctx, group, v.WallID)
		if err != nil {
			return err
		}

		if mapped {
			return s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot)
		}

		for _, existing := range s.cfg.ExistingPosts {
			if existing.VKGroupID == group && existing.VKPostID == v.WallID {
				return s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot)
			}
		}

		if err := s.postRepo.SetAutoWallState(ctx, v, v.WallID, "deleting", snapshot); err != nil {
			return err
		}

		v.State = "deleting"
		if err := client.DeleteAutoWallPostOnce(ctx, group, v.WallID); err != nil {
			return fmt.Errorf("VK auto wall deletion outcome unknown for post %d: %w", v.WallID, err)
		}
	}

	// Для сохранённого намерения проверяем результат. Повторно wall.delete не отправляем.
	post, err := client.ReadAutoWallPost(ctx, group, v.WallID)
	if err != nil {
		return err
	}

	if post != nil || snapshot == "" {
		return errors.Join(fmt.Errorf("VK auto wall deletion not confirmed for post %d", v.WallID),
			s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot))
	}

	videoErr := verifyVideo(ctx, group, id, v.Video)
	after, commentErr := snapshotTarget(time.Time{})
	if videoErr != nil || commentErr != nil || after != snapshot {
		return errors.Join(fmt.Errorf("VK auto wall cleanup integrity not confirmed for post %d", v.WallID),
			videoErr, commentErr, s.postRepo.SetAutoWallState(ctx, v, v.WallID, "blocked", snapshot))
	}

	return s.postRepo.SetAutoWallState(ctx, v, v.WallID, "done", snapshot)
}
