package service

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type commentAlbum struct {
	items       []telegram.Comment
	canonicalID int
	alreadySent bool
}

func groupCommentAlbums(replies []telegram.Comment) []commentAlbum {
	var albums []commentAlbum
	groups := make(map[int64]int)
	for _, reply := range replies {
		if reply.GroupedID != 0 && len(reply.Media) > 0 {
			if index, exists := groups[reply.GroupedID]; exists {
				albums[index].items = append(albums[index].items, reply)
				continue
			}
			groups[reply.GroupedID] = len(albums)
		}
		albums = append(albums, commentAlbum{items: []telegram.Comment{reply}})
	}
	for i := range albums {
		album := &albums[i]
		slices.SortFunc(album.items, func(a, b telegram.Comment) int { return cmp.Compare(a.MessageID, b.MessageID) })
		album.canonicalID = album.items[0].MessageID
	}
	return albums
}

func (album commentAlbum) IDs() []int {
	ids := make([]int, 0, len(album.items))
	for _, item := range album.items {
		ids = append(ids, item.MessageID)
	}
	return ids
}

func resolveCommentAlbums(ctx context.Context, repo *repository.CommentRepository, postID int64, replies []telegram.Comment, force bool) ([]commentAlbum, error) {
	albums := groupCommentAlbums(replies)
	resolved := make([]commentAlbum, 0, len(albums))
	for _, album := range albums {
		if album.items[0].GroupedID == 0 || len(album.items[0].Media) == 0 {
			resolved = append(resolved, album)
			continue
		}
		canonical, split, err := repo.ExistingAlbumComment(ctx, postID, album.IDs())
		if err != nil {
			return nil, err
		}
		if split {
			for _, item := range album.items {
				resolved = append(resolved, commentAlbum{items: []telegram.Comment{item}, canonicalID: item.MessageID})
			}
			continue
		}
		if canonical != 0 && !force {
			album.canonicalID = canonical
			album.alreadySent = true
		}
		resolved = append(resolved, album)
	}
	return resolved, nil
}

func albumCommentParents(albums []commentAlbum, rawParents map[int]int) map[int]int {
	canonical := make(map[int]int)
	for _, album := range albums {
		for _, item := range album.items {
			canonical[item.MessageID] = album.canonicalID
		}
	}
	parents := make(map[int]int)
	for _, album := range albums {
		for _, item := range album.items {
			parent := canonical[rawParents[item.MessageID]]
			if parent != 0 && parent != album.canonicalID {
				parents[album.canonicalID] = parent
				break
			}
		}
	}
	return parents
}

func (s *MigrationService) storeCommentAlbums(ctx context.Context, postID int64, threadID int, replies []telegram.Comment, force bool) error {
	repo, unlock, err := s.commentRepo.LockPost(ctx, postID)
	if err != nil {
		return err
	}
	defer unlock()

	if force {
		// Reset only pending/failed comments; preserve completed ones with their IDs and progress
		// Completed comments that were incorrectly marked as such will be restored by migrating missing parts
		if _, err := s.commentRepo.DB().ExecContext(ctx, `DELETE FROM comments WHERE post_id = $1 AND status != 'completed'`, postID); err != nil {
			return fmt.Errorf("delete pending/failed comments for backfill: %w", err)
		}
	}

	albums, err := resolveCommentAlbums(ctx, repo, postID, replies, force)
	if err != nil {
		return err
	}
	parents := albumCommentParents(albums, telegramCommentParents(replies))
	for _, album := range albums {
		if album.alreadySent {
			continue
		}
		first := album.items[0]
		comment := &domain.Comment{
			PostID: postID, TelegramMessageID: album.canonicalID,
			TelegramReplyToID: parents[album.canonicalID], CreatedAt: first.Date, Status: domain.StatusPending,
		}
		var captions []string
		for _, item := range album.items {
			if item.Text != "" {
				captions = append(captions, item.Text)
			}
			if len(item.Media) > 0 {
				comment.TelegramMediaThreadID = threadID
			}
			if item.Date.Before(comment.CreatedAt) {
				comment.CreatedAt = item.Date
			}
		}
		comment.Text = formatCommentText(first.Author, strings.Join(captions, "\n\n"))
		if first.Poll != nil {
			comment.Text = commentPollText(comment.Text, first.Poll)
		}
		if len(album.items) > 1 {
			comment.TelegramAlbumIDs = album.IDs()
		}
		if err := repo.Create(ctx, comment); err != nil {
			return fmt.Errorf("store Telegram comment %d: %w", album.canonicalID, err)
		}
	}
	return nil
}
