package service

import (
	"context"
	"errors"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
)

func commentTextWithVideoLinks(text, links string) string {
	if links == "" {
		return text
	}
	return strings.TrimSpace(text + "\n" + links)
}

func (s *MigrationService) checkLegacyCommentVideos(ctx context.Context, mapping domain.ChannelMapping) error {
	comments, err := s.postRepo.LegacyCommentVideos(ctx, mapping)
	if err != nil {
		return err
	}
	var result error
	for _, comment := range comments {
		videoID := strings.TrimPrefix(comment.VKAttachment, "video")
		text, link, err := s.vkClient.CommentWithOnlyVideoLink(ctx, mapping.VKGroupID, comment.VKCommentID, videoID)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		var edit *domain.PostLinkEdit
		if link != "" {
			edit = &domain.PostLinkEdit{
				OriginalText: comment.Text, SentText: commentTextWithVideoLinks(text, link),
				VideoAttachments: []string{comment.VKAttachment},
			}
		}
		result = errors.Join(result, s.postRepo.RecordLegacyCommentVideo(ctx, comment.ID, edit))
	}
	return result
}
