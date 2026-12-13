package service

import (
	"context"
	"fmt"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func (s *MigrationService) newPostCommentMode() domain.CommentMode {
	if s.cfg.CommentMode == "" {
		return domain.CommentModeNone
	}

	return s.cfg.CommentMode
}

func (s *MigrationService) discussionComments(ctx context.Context, channelID int64, postIDs []int, replies []telegram.Comment) ([]telegram.Comment, error) {
	if len(replies) == 0 {
		return nil, nil
	}

	linked, err := s.tgClient.LinkedDiscussionID(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("resolve linked discussion for Telegram channel %d: %w", channelID, err)
	}

	source := telegram.RawChannelID(channelID)
	linked = telegram.RawChannelID(linked)
	if linked <= 0 || source <= 0 || linked == source {
		return nil, nil
	}

	postIDsSet := make(map[int]struct{}, len(postIDs))
	for _, id := range postIDs {
		postIDsSet[id] = struct{}{}
	}

	parents := make(map[int]int, len(replies))
	resolved := make(map[int]int, len(replies))
	foreign := make(map[int]bool)
	var allowed []telegram.Comment
	for _, reply := range replies {
		if reply.MessageID <= 0 {
			continue
		}
		if telegram.RawChannelID(reply.DiscussionID) != linked {
			foreign[reply.MessageID] = true
			continue
		}
		if _, forwarded := postIDsSet[reply.ForwardedChannelPostID]; forwarded && reply.ForwardedChannelPostID > 0 {
			continue
		}

		sender := telegram.RawChannelID(reply.SenderChannelID)
		if sender == linked || sender == source {
			reply.SenderChannelID = sender
			reply.DiscussionID = linked
			resolved[reply.MessageID] = reply.MessageID
			allowed = append(allowed, reply)
			continue
		}

		parents[reply.MessageID] = reply.ReplyToID
	}

	var path []int
	for i := range allowed {
		reply := &allowed[i]
		id := reply.ReplyToID
		if id <= 0 || id >= reply.MessageID {
			reply.ReplyToID = 0
			continue
		}

		// Неизвестный непосредственный ID сохраняем для штатной привязки к альбому поста.
		if _, excluded := parents[id]; !excluded {
			if parent, known := resolved[id]; known {
				reply.ReplyToID = parent
			} else if foreign[id] {
				reply.ReplyToID = 0
			}
			continue
		}

		path = path[:0]
		ancestor := 0
		for id > 0 {
			if parent, known := resolved[id]; known {
				ancestor = parent
				break
			}
			next, known := parents[id]
			if !known {
				break
			}

			// Помечаем посещённый ID. Ответ может ссылаться только на более раннее сообщение.
			resolved[id] = 0
			path = append(path, id)
			if next >= id {
				break
			}
			id = next
		}
		for _, visited := range path {
			resolved[visited] = ancestor
		}
		reply.ReplyToID = ancestor
	}

	return allowed, nil
}

// commentPublicationAllowed проверяет сохранённый допуск перед созданием новой части в VK.
func commentPublicationAllowed(post *domain.Post, comment *domain.Comment) bool {
	return post.CommentMode != domain.CommentModeNone &&
		(post.CommentMode != domain.CommentModeDiscussion || comment.TelegramSenderChannelID > 0)
}
