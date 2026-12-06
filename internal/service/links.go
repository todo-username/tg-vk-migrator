package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

var textURL = regexp.MustCompile("(?i)(?:https?://|tg://|(?:www\\.)?(?:t\\.me|telegram\\.me)/)[^\\s<>()\\[\\]{}\\x22«»“”]+")
var postPath = regexp.MustCompile("(?i)^(?:s/)?([a-z0-9_]+)/([0-9]+)/?$")
var privatePostPath = regexp.MustCompile("^c/([0-9]+)/([0-9]+)/?$")

type telegramPostLink struct {
	channelID int64
	username  string
	messageID int
}

func parseTelegramPostLink(raw string) telegramPostLink {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return telegramPostLink{}
	}
	// A VK wall link cannot represent album items, comments, threads or timestamps.
	query := parsed.Query()
	for _, key := range []string{"thread", "comment", "t", "task", "option"} {
		if query.Has(key) {
			return telegramPostLink{}
		}
	}
	// Keep the existing rewrite of Telegram's /s/ web previews. The
	// direct message links we generate use the documented deep-link paths.
	if query.Has("single") && !strings.HasPrefix(strings.ToLower(parsed.Path), "/s/") {
		return telegramPostLink{}
	}
	host := strings.TrimPrefix(strings.ToLower(parsed.Host), "www.")
	if parsed.Scheme == "tg" {
		switch host {
		case "privatepost":
			return privateTelegramPostLink(query.Get("channel"), query.Get("post"))
		case "resolve":
			if query.Get("domain") != "" {
				id, _ := strconv.Atoi(query.Get("post"))
				return telegramPostLink{username: query.Get("domain"), messageID: id}
			}
		}
		return telegramPostLink{}
	}
	if host != "t.me" && host != "telegram.me" {
		return telegramPostLink{}
	}
	path := strings.TrimPrefix(parsed.Path, "/")
	if parts := privatePostPath.FindStringSubmatch(path); parts != nil {
		return privateTelegramPostLink(parts[1], parts[2])
	}
	if parts := postPath.FindStringSubmatch(path); parts != nil && !strings.EqualFold(parts[1], "c") {
		id, _ := strconv.Atoi(parts[2])
		return telegramPostLink{username: parts[1], messageID: id}
	}
	return telegramPostLink{}
}

func privateTelegramPostLink(channel, message string) telegramPostLink {
	channelID, _ := strconv.ParseInt(channel, 10, 64)
	messageID, _ := strconv.Atoi(message)
	return telegramPostLink{channelID: channelID, messageID: messageID}
}

func (s *MigrationService) rewritePostLinks(ctx context.Context, source domain.ChannelMapping, text string) (string, bool, error) {
	return replaceTelegramPostLinks(text, func(ref telegramPostLink) (string, bool, error) {
		target, ok := s.linkTarget(source, ref)
		if !ok {
			return "", false, nil
		}
		id, err := s.postRepo.FindPublishedVKPost(ctx, target, ref.messageID)
		if err != nil {
			return "", false, err
		}
		if id == 0 {
			return "", true, nil
		}
		return fmt.Sprintf("https://vk.ru/wall-%d_%d", target.VKGroupID, id), false, nil
	})
}

// lookup reports whether an unchanged link is waiting for publication.
func replaceTelegramPostLinks(text string, lookup func(telegramPostLink) (replacement string, wait bool, err error)) (string, bool, error) {
	unresolved := false
	last := 0
	var result strings.Builder
	for _, span := range textURL.FindAllStringIndex(text, -1) {
		start, end := span[0], span[1]
		if start > 0 && isURLContinuation(text[start-1]) {
			continue
		}
		raw := text[start:end]
		trimmed := strings.TrimRight(raw, ".,!?;:'…*_~`|")
		ref := parseTelegramPostLink(trimmed)
		if ref.messageID <= 0 {
			continue
		}
		replacement, wait, err := lookup(ref)
		if err != nil {
			return "", false, err
		}
		unresolved = unresolved || wait
		if replacement == "" {
			continue
		}
		result.WriteString(text[last:start])
		// Keep literal text-formatting markers outside VK's autolink.
		if suffix := raw[len(trimmed):]; strings.ContainsAny(suffix, "*_~`|") {
			result.WriteByte('(')
			result.WriteString(replacement)
			result.WriteByte(')')
		} else {
			result.WriteString(replacement)
		}
		last = start + len(trimmed)
	}
	if last == 0 {
		return text, unresolved, nil
	}
	result.WriteString(text[last:])
	return result.String(), unresolved, nil
}

func isURLContinuation(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		strings.ContainsRune("@./-", rune(b))
}

func (s *MigrationService) linkTarget(source domain.ChannelMapping, link telegramPostLink) (domain.ChannelMapping, bool) {
	if link.channelID == telegram.RawChannelID(source.TelegramChannelID) ||
		link.username != "" && s.tgClient.ChannelHasUsername(source.TelegramChannelID, link.username) {
		return source, true
	}
	for channelID, groupID := range s.cfg.ChannelMappings {
		if link.channelID != telegram.RawChannelID(channelID) &&
			(link.username == "" || !s.tgClient.ChannelHasUsername(channelID, link.username)) {
			continue
		}
		return domain.ChannelMapping{TelegramChannelID: channelID, VKGroupID: groupID}, true
	}
	return domain.ChannelMapping{}, false
}

func (s *MigrationService) SyncPostLinks(ctx context.Context, mapping domain.ChannelMapping) error {
	result := s.checkLegacyCommentVideos(ctx, mapping)
	edits, err := s.postRepo.PendingLinkEdits(ctx, mapping)
	if err != nil {
		return errors.Join(result, err)
	}
	for _, edit := range edits {
		result = errors.Join(result, s.syncLinkEdit(ctx, mapping, edit))
	}
	return result
}

func (s *MigrationService) syncLinkEdit(ctx context.Context, mapping domain.ChannelMapping, edit repository.PendingPostLinkEdit) error {
	if edit.VKCommentID > 0 {
		repo, unlock, err := s.commentRepo.LockPost(ctx, edit.PostID)
		if err != nil {
			return err
		}
		defer unlock()
		fresh, err := s.postRepo.ReloadCommentLinkEdit(ctx, edit)
		if err != nil || fresh == nil {
			return err
		}
		edit = *fresh
		photoAttachments := slices.Concat(edit.Attachments, edit.VideoAttachments)
		ctx, err = commentPhotoContext(ctx, repo, edit.CommentID, photoAttachments)
		if err != nil {
			return err
		}
	}

	text, unresolved, err := s.rewritePostLinks(ctx, mapping, edit.OriginalText)
	attachments := edit.Attachments
	if err == nil && len(edit.VideoAttachments) > 0 {
		attachments, err = s.vkClient.CheckCommentVideos(ctx, edit.VideoAttachments, attachments)
		complete := len(attachments) == len(edit.VideoAttachments)
		if complete {
			edit.VideoAttachments = attachments
		}
		if errors.Is(err, vk.ErrCommentVideosProcessing) || err == nil && !complete {
			return s.postRepo.RecordLinkEdit(ctx, edit, true)
		}
		if err == nil {
			err = s.vkClient.RestoreCommentAttachments(ctx, edit.VKGroupID, edit.VKPostID, edit.VKCommentID, edit.SentText, text, attachments...)
		}
	} else if err == nil && (text != edit.SentText || !slices.Equal(attachments, edit.Attachments)) {
		if edit.VKCommentID > 0 && slices.ContainsFunc(attachments, func(attachment string) bool {
			return strings.HasPrefix(attachment, "photo")
		}) {
			err = s.vkClient.RestoreCommentAttachments(ctx, edit.VKGroupID, edit.VKPostID, edit.VKCommentID, edit.SentText, text, attachments...)
		} else if edit.VKCommentID > 0 {
			err = s.vkClient.EditComment(ctx, edit.VKGroupID, edit.VKCommentID, text, attachments...)
			if err == nil {
				err = s.vkClient.VerifyComment(ctx, edit.VKGroupID, edit.VKPostID, edit.VKCommentID, attachments...)
			}
		} else {
			err = s.vkClient.EditPostText(ctx, edit.VKGroupID, edit.VKPostID, text, attachments, edit.Carousel)
		}
	}
	if err != nil {
		return errors.Join(fmt.Errorf("update VK post %d, comment %d: %w", edit.VKPostID, edit.VKCommentID, err),
			s.postRepo.RecordLinkEdit(ctx, edit, true))
	}
	edit.SentText = text
	edit.Attachments = attachments
	edit.VideoAttachments = nil
	return s.postRepo.RecordLinkEdit(ctx, edit, unresolved)
}
