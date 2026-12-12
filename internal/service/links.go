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
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

var textURL = regexp.MustCompile("(?i)(?:https?://|tg://|(?:www\\.)?(?:t\\.me|telegram\\.me)/)[^\\s<>()\\[\\]{}\\x22«»“”]+")
var postPath = regexp.MustCompile("(?i)^(?:s/)?([a-z0-9_]+)/([0-9]+)/?$")
var publicUsernamePath = regexp.MustCompile(`(?i)^(?:s/)?([a-z][a-z0-9_]*)((?:/[0-9]+){1,2})?/?$`)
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

	// Ссылка на стену VK не может обозначать комментарий, ветку или позицию воспроизведения.
	query := parsed.Query()
	for _, key := range []string{"thread", "comment", "t", "task", "option"} {
		if query.Has(key) {
			return telegramPostLink{}
		}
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

// Публичные ссылки на username имеют одинаковую форму для каналов, групп и пользователей.
func publicTelegramUsername(raw string) (username string, profile bool) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	if host != "t.me" && host != "telegram.me" {
		return "", false
	}
	parts := publicUsernamePath.FindStringSubmatch(strings.TrimPrefix(u.Path, "/"))
	if parts == nil {
		return "", false
	}

	switch strings.ToLower(parts[1]) {
	case "s", "c", "joinchat", "addlist", "addstickers", "addemoji", "addtheme", "addstyle", "setlanguage",
		"share", "msg", "msg_url", "proxy", "socks", "iv", "login", "oauth", "confirmphone",
		"contact", "bg", "boost", "giftcode", "invoice", "addcontact", "passport", "premium", "stars",
		"call", "m", "nft", "collectible", "apps", "faq", "privacy", "tos":
		return "", false
	}
	query := u.Query()
	for _, key := range []string{"start", "startapp", "startgroup", "startchannel", "game", "attach",
		"startattach", "choose", "direct", "boost", "album", "voicechat", "videochat", "livestream", "text"} {
		if query.Has(key) {
			return "", false
		}
	}

	return parts[1], parts[2] == ""
}

func (s *MigrationService) describeTelegramLink(source domain.ChannelMapping, raw string, channelID int64) (
	telegramPostLink, domain.ChannelMapping, bool, string,
) {
	ref := parseTelegramPostLink(raw)
	username, profile := publicTelegramUsername(raw)
	if channelID > 0 && ref.username != "" {
		ref.channelID, ref.username = channelID, ""
	}
	if ref.messageID > 0 {
		if target, ok := s.linkTarget(source, ref); ok {
			return ref, target, true, ""
		}
	}
	if username == "" {
		return ref, domain.ChannelMapping{}, false, ""
	}

	target, known := s.linkTarget(source, telegramPostLink{username: username})
	if known {
		if profile {
			return ref, target, true, fmt.Sprintf("https://vk.ru/club%d", target.VKGroupID)
		}

		// Внутренние ссылки на ветки и специальные позиции сохраняем как раньше.
		return ref, target, false, ""
	}

	return ref, domain.ChannelMapping{}, false, "@" + username
}

func privateTelegramPostLink(channel, message string) telegramPostLink {
	channelID, _ := strconv.ParseInt(channel, 10, 64)
	messageID, _ := strconv.Atoi(message)

	return telegramPostLink{channelID: channelID, messageID: messageID}
}

func (s *MigrationService) rewritePostLinks(ctx context.Context, source domain.ChannelMapping, text string) (string, bool, error) {
	return s.replacePostLinks(ctx, source, text, nil, 0)
}

func (s *MigrationService) rewritePublicationText(ctx context.Context, mapping domain.ChannelMapping, original, replyContext string, targets ...domain.TelegramMessageRef) (string, bool, error) {
	text, unresolved, err := s.rewritePostLinks(ctx, mapping, original)
	if err != nil || replyContext == "" {
		return text, unresolved, err
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	checked := make(map[string]bool)
	lines := strings.Split(replyContext, "\n")
	seen := make(map[string]bool, len(lines))
	reply := make([]string, 0, len(lines))
	for i, line := range lines {
		var channelID int64
		if i < len(targets) {
			channelID = targets[i].ChannelID
		} else if strings.HasPrefix(line, "Ответ на элемент №") && strings.Contains(line, " альбома публикации: ") {
			// Подпись альбома публикации формируется только для исходного канала поста.
			channelID = telegram.RawChannelID(mapping.TelegramChannelID)
		}
		rendered, pending, err := s.replacePostLinks(lookupCtx, mapping, line, checked, channelID)
		if err != nil {
			return "", false, err
		}
		unresolved = unresolved || pending
		if rendered != "" && !seen[rendered] {
			reply = append(reply, rendered)
			seen[rendered] = true
		}
	}
	return appendReplyContext(text, strings.Join(reply, "\n")), unresolved, nil
}

func (s *MigrationService) replacePostLinks(ctx context.Context, source domain.ChannelMapping, text string, checked map[string]bool, channelID int64) (string, bool, error) {
	return replaceTelegramLinks(text, true, func(raw string) (string, bool, error) {
		ref, target, internal, replacement := s.describeTelegramLink(source, raw, channelID)
		if replacement != "" || !internal {
			return replacement, false, nil
		}

		id, err := s.postRepo.FindPublishedVKPost(ctx, target, ref.messageID)
		if err != nil {
			if checked != nil && ctx.Err() != nil {
				return "", true, nil
			}
			return "", false, err
		}

		if id == 0 {
			return "", true, nil
		}

		link := fmt.Sprintf("https://vk.ru/wall-%d_%d", target.VKGroupID, id)
		if checked != nil {
			available, found := checked[link]
			if !found {
				available = s.vkClient.CheckWallPost(ctx, target.VKGroupID, id) == nil
				checked[link] = available
			}
			if !available {
				return "", true, nil
			}
		}
		return link, false, nil
	})
}

func replaceTelegramLinks(text string, wrapVK bool, lookup func(string) (replacement string, wait bool, err error)) (string, bool, error) {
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
		replacement, wait, err := lookup(trimmed)
		if err != nil {
			return "", false, err
		}
		unresolved = unresolved || wait

		if replacement == "" {
			continue
		}
		result.WriteString(text[last:start])

		// Оставляем символы форматирования за пределами ссылки, которую распознаёт VK.
		if suffix := raw[len(trimmed):]; wrapVK && strings.HasPrefix(replacement, "https://vk.ru/") && strings.ContainsAny(suffix, "*_~`|") {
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
	if blocked, err := s.postRepo.HasPendingDocumentSave(ctx, mapping.TelegramChannelID, mapping.VKGroupID); err != nil || blocked {
		return err
	}

	result := s.checkLegacyCommentVideos(ctx, mapping)
	edits, err := s.postRepo.PendingLinkEdits(ctx, mapping)
	if err != nil {
		return errors.Join(result, err)
	}

	for _, edit := range edits {
		result = errors.Join(result, s.syncLinkEdit(ctx, mapping, edit))
	}

	if s.cfg != nil && s.cfg.VKRepairHistoricalLinks {
		result = errors.Join(result, s.repairHistoricalLinks(ctx, mapping))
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

	replyContext := edit.ReplyContext
	if edit.VKCommentID > 0 {
		replyContext = commentReplyContext(replyContext)
	}
	text, unresolved, err := s.rewritePublicationText(ctx, mapping, edit.OriginalText, replyContext, edit.ReplyTargets...)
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
		if edit.VKCommentID > 0 {
			err = s.vkClient.RestoreCommentAttachments(ctx, edit.VKGroupID, edit.VKPostID, edit.VKCommentID, edit.SentText, text, attachments...)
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
