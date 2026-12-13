package service

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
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

func resolveCommentAlbums(ctx context.Context, repo commentRepository, postID int64, replies []telegram.Comment, force bool) ([]commentAlbum, error) {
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

		if canonical != 0 {
			album.canonicalID = canonical
			album.alreadySent = !force
		}
		resolved = append(resolved, album)
	}

	return resolved, nil
}

type commentAlbumParent struct {
	messageID   int
	canonicalID int
}

func albumCommentParents(albums []commentAlbum, rawParents map[int]int) map[int]commentAlbumParent {
	canonical := make(map[int]int)
	for _, album := range albums {
		for _, item := range album.items {
			canonical[item.MessageID] = album.canonicalID
		}
	}

	parents := make(map[int]commentAlbumParent)
	for _, album := range albums {
		for _, item := range album.items {
			parentID := rawParents[item.MessageID]
			parent := canonical[parentID]
			if parent != 0 && parent != album.canonicalID {
				parents[album.canonicalID] = commentAlbumParent{messageID: parentID, canonicalID: parent}
				break
			}
		}
	}

	return parents
}

func (s *MigrationService) storeCommentAlbums(ctx context.Context, postID int64, threadID int, replies []telegram.Comment, postTargets map[int]albumReplyTarget, force bool) error {
	repo, unlock, err := s.commentRepo.LockPost(ctx, postID)
	if err != nil {
		return err
	}
	defer unlock()

	albums, err := resolveCommentAlbums(ctx, repo, postID, replies, force)
	if err != nil {
		return err
	}

	parents := albumCommentParents(albums, telegramCommentParents(replies))
	byMessage := make(map[int]telegram.Comment, len(replies))

	for _, reply := range replies {
		byMessage[reply.MessageID] = reply
	}

	for _, album := range albums {
		if album.alreadySent {
			continue
		}

		first := album.items[0]
		parent := parents[album.canonicalID]
		comment := &domain.Comment{
			PostID: postID, TelegramMessageID: album.canonicalID,
			TelegramSenderChannelID: first.SenderChannelID,
			TelegramReplyToID:       parent.canonicalID, CreatedAt: first.Date, Status: domain.StatusPending,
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

		audioOnly := audioOnlyCommentAlbum(album.items)
		comment.TelegramAudioOnly = &audioOnly
		comment.TelegramHeader = commentHeader(first, byMessage[parent.messageID])
		comment.ReplyContext = s.albumReplyContext(album, parent, postTargets)
		comment.Text = strings.Join(captions, "\n\n")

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

func audioOnlyCommentAlbum(items []telegram.Comment) bool {
	for _, item := range items {
		if item.Poll != nil || len(item.Media) == 0 {
			return false
		}

		for _, media := range item.Media {
			if media.Type != domain.MediaTypeAudio {
				return false
			}
		}
	}

	return len(items) > 0
}

// У ранее импортированных комментариев тип медиа не сохранён.
func (s *MigrationService) legacyCommentAudioOnly(ctx context.Context, channelID int64, comment *domain.Comment, threads map[int]map[int]telegram.Comment) (*bool, error) {
	threadID := comment.TelegramMediaThreadID
	source, ok := threads[threadID]
	if !ok {
		replies, err := s.tgClient.GetComments(ctx, channelID, threadID)
		if err != nil {
			return nil, err
		}

		source = make(map[int]telegram.Comment, len(replies))
		for _, reply := range replies {
			source[reply.MessageID] = reply
		}
		threads[threadID] = source
	}

	ids := comment.TelegramAlbumIDs
	if len(ids) == 0 {
		ids = []int{comment.TelegramMessageID}
	}

	items := make([]telegram.Comment, 0, len(ids))
	for _, id := range ids {
		item, ok := source[id]
		if !ok {
			return nil, nil
		}

		items = append(items, item)
	}

	audioOnly := audioOnlyCommentAlbum(items)

	return &audioOnly, nil
}

func commentHeader(author, parent telegram.Comment) string {
	name := withoutCommentHeaderMentions(commentAuthorName(author.Author))
	if parent.MessageID == 0 {
		return name
	}

	target := withoutCommentHeaderMentions(commentAuthorName(parent.Author))
	if target == "" {
		target = parent.ChannelTitle
		if target == "" {
			target = "Канал"
		}
	}

	if name == "" {
		return "→ " + target
	}

	return name + " → " + target
}

var legacyCommentNumericID = regexp.MustCompile(` \(@id[0-9]+\)?$`)
var legacyCommentDoubleID = regexp.MustCompile(` \(@id[0-9]+(\) \(@([A-Za-z0-9_]+)\)| \(@([A-Za-z0-9_]+)\)\))$`)

var commentAuthorMention = regexp.MustCompile(` \(@([A-Za-z0-9_]+)\)$`)

// withoutCommentHeaderMentions меняет только суффиксы в служебной подписи.
func withoutCommentHeaderMentions(header string) string {
	return withoutCommentMentions(header, true)
}

func withoutCommentMentions(header string, includeRecipient bool) string {
	if strings.ContainsAny(header, "\r\n") || strings.Count(header, " → ") > 1 {
		return header
	}
	if target, replyOnly := strings.CutPrefix(header, "→ "); replyOnly {
		if includeRecipient {
			return "→ " + commentAuthorMention.ReplaceAllString(target, " ($1)")
		}

		return header
	}

	author, target, reply := strings.Cut(header, " → ")
	author = commentAuthorMention.ReplaceAllString(author, " ($1)")
	if reply {
		if includeRecipient {
			target = commentAuthorMention.ReplaceAllString(target, " ($1)")
		}

		return author + " → " + target
	}

	return author
}

func withoutLegacyCommentDoubleID(name string) string {
	return legacyCommentDoubleID.ReplaceAllString(name, " (@${2}${3})")
}

func withoutLegacyTelegramHeader(header string) string {
	return repairCommentHeader(header, true)
}

// repairCommentHeader изменяет только зарезервированные значения в служебной подписи.
func repairCommentHeader(header string, fixIDs bool) string {
	if strings.ContainsAny(header, "\r\n") || strings.Count(header, " → ") > 1 {
		return header
	}

	clean := func(name string) string {
		if fixIDs {
			return withoutLegacyCommentDoubleID(name)
		}

		return name
	}

	author, target, reply := strings.Cut(header, " → ")
	if !reply {
		if header == "Пользователь Telegram" {
			return "Пользователь"
		}

		if strings.HasPrefix(header, "→ ") {
			return "→ " + withoutLegacyTelegramTarget(clean(strings.TrimPrefix(header, "→ ")))
		}

		return clean(header)
	}

	if author == "Пользователь Telegram" {
		author = "Пользователь"
	}

	return clean(author) + " → " + withoutLegacyTelegramTarget(clean(target))
}

func withoutLegacyTelegramTarget(target string) string {
	switch target {
	case "Пользователь Telegram":
		return "Пользователь"
	case "Канал Telegram":
		return "Канал"
	default:
		return target
	}
}
