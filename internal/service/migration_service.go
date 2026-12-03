package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

const (
	vkMaxAttachments           = 10
	vkMaxAttachmentsPerComment = 2
	commentCheckBatchSize      = 25
)

// CommentAttachmentPartInfo содержит информацию о части комментария при планировании.
type CommentAttachmentPartInfo struct {
	PartIndex   int      // Индекс части комментария (0-based)
	Attachments []string // Вложения для этой части
	GUID        string   // GUID для этой части (уникален)
	ReplyToID   int64    // ID комментария-родителя для реплая
	Text        string   // Текст для части (только у первой)
}

// PlanCommentAttachmentBatches планирует разбиение вложений на части комментариев.
// VK API позволяет максимум vkMaxAttachmentsPerComment вложений на один комментарий.
// Первая часть содержит текст и отвечает на родительский комментарий (если есть).
// Последующие части пустые по тексту и не имеют reply_to_comment.
func PlanCommentAttachmentBatches(text string, attachments []string, replyToID int64, baseGUID string) []CommentAttachmentPartInfo {
	if len(attachments) == 0 {
		// Текст-only комментарий
		return []CommentAttachmentPartInfo{
			{
				PartIndex:   0,
				GUID:        baseGUID + "_0",
				ReplyToID:   replyToID,
				Text:        text,
				Attachments: nil,
			},
		}
	}

	var parts []CommentAttachmentPartInfo
	for i := 0; i < len(attachments); i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > len(attachments) {
			end = len(attachments)
		}
		batch := attachments[i:end]

		// Текст только у первой части
		partText := ""
		if i == 0 {
			partText = text
		}

		// ReplyToID только у первой части
		partReplyToID := int64(0)
		if i == 0 {
			partReplyToID = replyToID
		}

		parts = append(parts, CommentAttachmentPartInfo{
			PartIndex:   len(parts),
			GUID:        baseGUID + "_" + fmt.Sprintf("%d", len(parts)),
			ReplyToID:   partReplyToID,
			Text:        partText,
			Attachments: batch,
		})
	}

	return parts
}

// commentAttachmentFormat converts VK video attachment ID to format suitable for comments.
// VK requires different attachment formats for posts vs comments:
// - Posts: video{owner}_{id}
// - Comments: video-{owner}_{id}
// Input can be "video{owner}_{id}", "video-{owner}_{id}", or "{owner}_{id}" (from uploadMedia).
// Only processes video attachments; returns other types unchanged.
func commentAttachmentFormat(attachment string) string {
	// If not a video attachment, return as is
	if !strings.HasPrefix(attachment, "video") && !strings.Contains(attachment, "_") {
		return attachment
	}

	// If already has video- prefix, return as is
	if strings.HasPrefix(attachment, "video-") {
		return attachment
	}

	// Has video prefix without dash (posts format)
	if strings.HasPrefix(attachment, "video") {
		trimmed := strings.TrimPrefix(attachment, "video")
		trimmed = strings.TrimPrefix(trimmed, "-")
		return "video-" + trimmed
	}

	// From uploadMedia format: "{owner}_{id}" -> "video-{owner}_{id}"
	// Only process if it looks like an owner_id (starts with digit or negative sign followed by digit)
	// and contains underscore
	if strings.HasPrefix(attachment, "-") || (len(attachment) > 0 && attachment[0] >= '0' && attachment[0] <= '9') {
		if idx := strings.Index(attachment, "_"); idx > 0 {
			trimmed := strings.TrimPrefix(attachment, "-")
			return "video-" + trimmed
		}
	}

	return attachment
}

// commentAttachmentFormatForShortVideo converts VK attachment ID to clip- format for short videos.
// Converts video{owner}_{id} or video-{owner}_{id} to clip-{owner}_{id}
func commentAttachmentFormatForShortVideo(attachment string) string {
	if strings.HasPrefix(attachment, "video") {
		trimmed := strings.TrimPrefix(attachment, "video")
		// Remove leading dash if present
		trimmed = strings.TrimPrefix(trimmed, "-")
		return "clip-" + trimmed
	}
	return attachment
}

// commentRepository интерфейс для работы с комментариями.
// Используется для мокирования в тестах.
// commentRepository is an alias to repository.CommentRepositoryInterface for convenience.
// This allows using the interface without fully qualifying the package name.
type commentRepository = repository.CommentRepositoryInterface

// VKClient defines the interface for VK API operations.
// This allows mocking in tests.
type VKClient interface {
	CreatePost(ctx context.Context, groupID int64, text string, attachments []string, guid string, carousel bool) (int64, error)
	EditPostText(ctx context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error
	CreateComment(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error)
	EditComment(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error
	UploadPhoto(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadVideo(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadDocument(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	CreatePoll(ctx context.Context, groupID int64, question string, options []string, multiple, anonymous bool) (string, error)
	PrepareCommentVideos(ctx context.Context, attachments []string) ([]string, string, error)
	CheckCommentVideos(ctx context.Context, attachments, published []string) ([]string, string, error)
	CommentWithOnlyVideoLink(ctx context.Context, groupID, commentID int64, videoID string) (string, string, error)
	UploadStoryMedia(ctx context.Context, groupID int64, data []byte, video bool) (string, error)
	PublishStory(ctx context.Context, groupID int64, uploadResult string) (int64, error)
	SetGroupAvatar(ctx context.Context, groupID int64, image []byte) error
	SetChatAvatar(ctx context.Context, chatID int64, image []byte) error
	CheckWallUpload(ctx context.Context, groupID int64) error
	GetGroupInfo(ctx context.Context, groupID int64) error
	CheckWallPost(ctx context.Context, groupID, postID int64) error
}

type MigrationService struct {
	tgClient    TelegramDownloader
	vkClient    VKClient
	postRepo    *repository.PostRepository
	mediaRepo   *repository.MediaRepository
	commentRepo commentRepository
	storyRepo   *repository.StoryRepository
	avatarRepo  *repository.AvatarRepository
	cfg         *config.Config
	log         logger.Logger
}

// TelegramDownloader определяет минимальный набор методов, необходимых для работы
// с Telegram API. Это позволяет мокать его в тестах.
type TelegramDownloader interface {
	DownloadCommentMedia(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error)
	DownloadMedia(ctx context.Context, channelID int64, messageID int, mediaIndex int, maxSize int64) (*telegram.DownloadedFile, error)
	GetComments(ctx context.Context, channelID int64, messageID int) ([]telegram.Comment, error)
	GetCommentThreads(ctx context.Context, channelID int64, messageIDs []int) (map[int]telegram.CommentThread, error)
	GetChannelHistory(ctx context.Context, channelID int64, minID int) ([]telegram.Message, error)
	DownloadCommentAttachments(ctx context.Context, channelID int64, threadID, commentID, limit int, maxSize int64, upload func(*telegram.DownloadedFile) error) error
	DownloadAvatar(ctx context.Context, avatar *telegram.Avatar) ([]byte, error)
	ChannelAvatar(ctx context.Context, channelID int64) (*telegram.Avatar, error)
	ChatAvatar(ctx context.Context, chatID int64) (*telegram.Avatar, error)
	ChannelHasUsername(channelID int64, username string) bool
	ActiveStories(ctx context.Context, channelID int64) ([]int, error)
	DownloadStory(ctx context.Context, channelID int64, storyID int, maxFileSize int64) (*telegram.DownloadedFile, time.Time, error)
}

func NewMigrationService(
	tgClient *telegram.Client,
	vkClient VKClient,
	postRepo *repository.PostRepository,
	mediaRepo *repository.MediaRepository,
	commentRepo commentRepository,
	storyRepo *repository.StoryRepository,
	avatarRepo *repository.AvatarRepository,
	cfg *config.Config,
	log logger.Logger,
) *MigrationService {
	return &MigrationService{
		tgClient:    tgClient,
		vkClient:    vkClient,
		postRepo:    postRepo,
		mediaRepo:   mediaRepo,
		commentRepo: commentRepo,
		storyRepo:   storyRepo,
		avatarRepo:  avatarRepo,
		cfg:         cfg,
		log:         log,
	}
}

// PostError означает, что пост не удалось перенести в этом цикле.
// Обработка канала останавливается, чтобы сохранить хронологический порядок.
type PostError struct {
	PostID int64
	Err    error
}

func (e *PostError) Error() string {
	return fmt.Sprintf("post %d failed: %v", e.PostID, e.Err)
}

func (e *PostError) Unwrap() error { return e.Err }

func (s *MigrationService) MigrateChannel(ctx context.Context, mapping domain.ChannelMapping) error {
	s.log.Info("Starting channel migration",
		"telegram_channel_id", mapping.TelegramChannelID,
		"vk_group_id", mapping.VKGroupID)

	// Каждый цикл догружаем новые сообщения (при первом запуске — всю историю).
	if err := s.fetchAndStorePosts(ctx, mapping); err != nil {
		return fmt.Errorf("failed to fetch posts: %w", err)
	}

	if err := s.linkExistingPosts(ctx, mapping); err != nil {
		return err
	}

	stats, err := s.postRepo.GetStats(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
	if err != nil {
		return fmt.Errorf("failed to get stats: %w", err)
	}
	s.log.Info("Channel stats",
		"telegram_channel_id", mapping.TelegramChannelID,
		"pending", stats[domain.StatusPending],
		"completed", stats[domain.StatusCompleted],
		"failed", stats[domain.StatusFailed],
		"skipped", stats[domain.StatusSkipped])

	for i := 0; i < s.cfg.BatchSize; i++ {
		post, err := s.postRepo.GetNextPost(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
		if err != nil || post == nil {
			return err
		}
		if post.Status == domain.StatusProcessing {
			return &PostError{PostID: post.ID, Err: errors.New("post is already processing")}
		}
		if post.RetryAfter != nil && time.Now().Before(*post.RetryAfter) {
			return &PostError{PostID: post.ID, Err: fmt.Errorf("post retry scheduled for %s: %s", post.RetryAfter.Format(time.RFC3339), post.ErrorMessage)}
		}
		if err := s.migratePost(ctx, post); err != nil {
			return &PostError{PostID: post.ID, Err: err}
		}
	}
	return nil
}

// groupMessages объединяет сообщения альбомов (одинаковый GroupedID) в один пост.
// На вход — сообщения в хронологическом порядке.
func groupMessages(messages []telegram.Message) [][]telegram.Message {
	var groups [][]telegram.Message
	for _, msg := range messages {
		n := len(groups)
		if msg.GroupedID != 0 && n > 0 && groups[n-1][0].GroupedID == msg.GroupedID {
			groups[n-1] = append(groups[n-1], msg)
			continue
		}
		groups = append(groups, []telegram.Message{msg})
	}
	return groups
}

func (s *MigrationService) fetchAndStorePosts(ctx context.Context, mapping domain.ChannelMapping) error {
	minID, err := s.postRepo.MaxMessageID(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
	if err != nil {
		return fmt.Errorf("failed to get last message id: %w", err)
	}

	messages, err := s.tgClient.GetChannelHistory(ctx, mapping.TelegramChannelID, minID)
	if err != nil {
		return fmt.Errorf("failed to get channel history: %w", err)
	}
	if len(messages) > 0 {
		s.log.Info("Fetched new messages from Telegram",
			"telegram_channel_id", mapping.TelegramChannelID,
			"vk_group_id", mapping.VKGroupID,
			"count", len(messages),
			"min_id", minID)
	}

	stored := 0
	for _, group := range groupMessages(messages) {
		first := group[0]
		post := &domain.Post{
			TelegramChannelID: mapping.TelegramChannelID,
			TelegramMessageID: first.MessageID,
			GroupedID:         first.GroupedID,
			VKGroupID:         mapping.VKGroupID,
			CreatedAt:         first.Date,
			Status:            domain.StatusPending,
		}

		var media []telegram.Media
		var captions []string
		for _, msg := range group {
			if msg.Date.Before(post.CreatedAt) {
				post.CreatedAt = msg.Date
			}
			if msg.Text != "" {
				captions = append(captions, msg.Text)
			}
			post.Carousel = post.Carousel || msg.Carousel
			media = append(media, msg.Media...)
			if msg.Poll != nil {
				post.HasPoll = true
				post.Poll = &domain.Poll{
					Question:      msg.Poll.Question,
					Options:       msg.Poll.Options,
					AllowMultiple: msg.Poll.AllowMultiple,
					Anonymous:     msg.Poll.Anonymous,
				}
			}
		}
		post.Text = strings.Join(captions, "\n\n")
		post.MediaCount = len(media)
		if len(media) > 0 {
			post.MediaType = media[0].Type
		}

		if post.Text == "" && len(media) == 0 && post.Poll == nil {
			// Например, геолокация, контакт или игра требуют ручного решения.
			post.Status = domain.StatusFailed
		}

		items := make([]*domain.Media, 0, len(media))
		for _, m := range media {
			key := fmt.Sprintf("%d:%d", mapping.TelegramChannelID, m.MessageID)
			if m.Index > 0 {
				key += fmt.Sprintf(":%d", m.Index)
			}
			items = append(items, &domain.Media{
				TelegramFileID:     key,
				TelegramMessageID:  m.MessageID,
				TelegramMediaIndex: m.Index,
				TelegramFileType:   m.Type,
				Status:             domain.StatusPending,
			})
		}
		if err := s.postRepo.CreateWithMedia(ctx, post, items); err != nil {
			return fmt.Errorf("failed to store post and media (message %d): %w", first.MessageID, err)
		}
		stored++
	}

	if stored > 0 {
		s.log.Info("Posts stored",
			"telegram_channel_id", mapping.TelegramChannelID,
			"vk_group_id", mapping.VKGroupID,
			"posts", stored)
	}
	if minID == 0 {
		return s.postRepo.MarkHistoryScanned(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
	}
	return nil
}

// BackfillComments copies comments to the existing VK post using its saved mapping.
func (s *MigrationService) BackfillComments(ctx context.Context, channelID int64, messageID int, force bool) error {
	groupID, ok := s.cfg.ChannelMappings[channelID]
	if !ok {
		return fmt.Errorf("Telegram channel %d has no VK mapping", channelID)
	}
	post, err := s.postRepo.GetByTelegramMessage(ctx, channelID, groupID, messageID)
	if err != nil {
		return fmt.Errorf("find imported Telegram post %d in channel %d: %w", messageID, channelID, err)
	}
	if post.VKPostID <= 0 {
		return fmt.Errorf("Telegram post %d has no completed VK publication", messageID)
	}

	messageIDs, err := s.commentMessageIDs(ctx, post)
	if err != nil {
		return err
	}
	threads, err := s.tgClient.GetCommentThreads(ctx, channelID, messageIDs)
	if err != nil {
		return err
	}
	var repairErr error
	if thread := firstCommentThread(messageIDs, threads); thread.MessageID != 0 {
		replies, err := s.tgClient.GetComments(ctx, channelID, thread.MessageID)
		if err != nil {
			return err
		}
		if err := s.storeCommentReplies(ctx, post.ID, thread.MessageID, replies, force); err != nil {
			return err
		}
		repairErr = s.repairCommentAnimations(ctx, post, thread.MessageID, replies)
	}
	return errors.Join(repairErr, s.migrateComments(ctx, post, post.VKPostID, force, true))
}

func (s *MigrationService) SyncComments(ctx context.Context, mapping domain.ChannelMapping) error {
	channelID := mapping.TelegramChannelID
	posts, err := s.postRepo.GetPostsForCommentCheck(ctx, channelID, mapping.VKGroupID, commentCheckBatchSize)
	if err != nil || len(posts) == 0 {
		return err
	}
	postMessageIDs := make([][]int, len(posts))
	var allMessageIDs []int
	var result error
	for i, post := range posts {
		ids, err := s.commentMessageIDs(ctx, &post.Post)
		if err != nil {
			result = errors.Join(result, err, s.postRepo.RecordCommentCheck(ctx, post.ID, post.ReplyCount, post.LastReplyID, post.RepliesChecked, false))
			continue
		}
		postMessageIDs[i] = ids
		allMessageIDs = append(allMessageIDs, ids...)
	}
	threads, err := s.tgClient.GetCommentThreads(ctx, channelID, allMessageIDs)
	if err != nil {
		return errors.Join(result, err)
	}
	for i, ids := range postMessageIDs {
		if len(ids) == 0 {
			continue
		}
		result = errors.Join(result, s.syncPostComments(ctx, &posts[i], firstCommentThread(ids, threads)))
	}
	return result
}

func (s *MigrationService) syncPostComments(ctx context.Context, post *repository.PostCommentCheck, thread telegram.CommentThread) error {
	needsRead := thread.MessageID != 0 && (post.NeedsFullRead || !post.RepliesChecked ||
		thread.ReplyCount != post.ReplyCount || thread.LastReplyID != post.LastReplyID)

	var readErr error
	if needsRead {
		readErr = s.storeComments(ctx, post.TelegramChannelID, post.ID, thread.MessageID)
	}
	read := needsRead && readErr == nil
	checked := true
	if readErr != nil {
		thread.ReplyCount, thread.LastReplyID = post.ReplyCount, post.LastReplyID
		checked = post.RepliesChecked
	}

	var migrationErr error
	if post.HasPending || read {
		migrationErr = s.migrateComments(ctx, &post.Post, post.VKPostID, true, false)
	}
	checkErr := s.postRepo.RecordCommentCheck(ctx, post.ID, thread.ReplyCount, thread.LastReplyID, checked, read)
	return errors.Join(readErr, migrationErr, checkErr)
}

func (s *MigrationService) commentMessageIDs(ctx context.Context, post *domain.Post) ([]int, error) {
	ids := []int{post.TelegramMessageID}
	if post.GroupedID == 0 {
		return ids, nil
	}
	media, err := s.mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return nil, fmt.Errorf("get album members for post %d: %w", post.ID, err)
	}
	for _, item := range media {
		if item.TelegramMessageID > post.TelegramMessageID {
			ids = append(ids, item.TelegramMessageID)
		}
	}
	return ids, nil
}

func firstCommentThread(messageIDs []int, threads map[int]telegram.CommentThread) telegram.CommentThread {
	var first telegram.CommentThread
	for _, id := range messageIDs {
		thread, ok := threads[id]
		if !ok {
			continue
		}
		if thread.ReplyCount > 0 {
			return thread
		}
		if first.MessageID == 0 {
			first = thread
		}
	}
	return first
}

func (s *MigrationService) storeComments(ctx context.Context, channelID, postID int64, messageID int) error {
	replies, err := s.tgClient.GetComments(ctx, channelID, messageID)
	if err != nil {
		return fmt.Errorf("fetch comments for Telegram message %d: %w", messageID, err)
	}
	return s.storeCommentReplies(ctx, postID, messageID, replies, false)
}

func (s *MigrationService) storeCommentReplies(ctx context.Context, postID int64, messageID int, replies []telegram.Comment, force bool) error {
	if err := s.storeCommentAlbums(ctx, postID, messageID, replies, force); err != nil {
		return err
	}
	s.log.Info("Telegram comments found", "post_id", postID, "count", len(replies))
	return nil
}

func (s *MigrationService) repairCommentAnimations(ctx context.Context, post *domain.Post, threadID int, replies []telegram.Comment) error {
	repo, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return err
	}
	defer unlock()

	var result error
	for _, reply := range replies {
		if len(reply.Media) != 1 || reply.Media[0].Index != 0 {
			continue
		}
		var previousType string
		switch reply.Media[0].Type {
		case domain.MediaTypeAnimation:
			previousType = "video"
		case domain.MediaTypeVideo:
			result = errors.Join(result, s.repairRoundVideoComment(ctx, repo, post, reply.MessageID))
			continue
		case domain.MediaTypeTGS:
			previousType = "photo"
		default:
			continue
		}
		comment, err := repo.GetPublishedCommentWithAttachment(ctx, post.ID, reply.MessageID, previousType)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if comment == nil {
			continue
		}
		file, err := s.tgClient.DownloadCommentMedia(ctx, post.TelegramChannelID, threadID, reply.MessageID, s.cfg.MaxFileSizeBytes())
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		var newAttachment string
		err = s.retryOperation(ctx, func() error {
			kind, id, err := s.uploadMedia(ctx, post.VKGroupID, file)
			if err != nil {
				return err
			}
			// Convert to comment-friendly format using commentAttachmentFormat
			newAttachment = kind + id
			if kind == "video" {
				newAttachment = commentAttachmentFormat(newAttachment)
			}
			return nil
		})
		if err != nil {
			result = errors.Join(result, fmt.Errorf("upload GIF for VK comment %d: %w", comment.TelegramMessageID, err))
			continue
		}

		// Parse existing attachments from vk_attachment to preserve non-animated attachments
		var existingAttachments []string
		if comment.VKAttachment != "" {
			existingAttachments = strings.Split(comment.VKAttachment, ",")
		}

		// Build full attachment list: replace animation based on position in reply.Media
		// Use the index from reply.Media[0] if available, otherwise add to the end
		var fullAttachments []string

		// Determine which position to replace based on existing attachments
		// If reply has media with Index, use that position; otherwise append newAttachment
		replaceIndex := -1
		if len(reply.Media) > 0 && reply.Media[0].Index >= 0 && reply.Media[0].Index < len(existingAttachments) {
			replaceIndex = reply.Media[0].Index
		}

		if replaceIndex >= 0 && replaceIndex < len(existingAttachments) {
			// Replace existing attachment at the same position
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
			fullAttachments[replaceIndex] = newAttachment
		} else if len(existingAttachments) < vkMaxAttachmentsPerComment {
			// Add new attachment if we have space (no existing attachments or can append)
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
			fullAttachments = append(fullAttachments, newAttachment)
		} else {
			// No space to add, just use existing attachments
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
		}

		// Get all VK comment IDs for batched comments
		vkCommentIDs := comment.VKCommentIDs
		if len(vkCommentIDs) == 0 {
			vkCommentIDs = []int64{comment.VKCommentID}
		}

		// Use PrepareCommentVideos to get the correct attachment format for comments
		attachments, _, err := s.vkClient.PrepareCommentVideos(ctx, fullAttachments)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("prepare comment videos for VK comment %d: %w", comment.TelegramMessageID, err))
			continue
		}
		if len(attachments) == 0 {
			result = errors.Join(result, fmt.Errorf("no attachments returned from PrepareCommentVideos for VK comment %d", comment.TelegramMessageID))
			continue
		}

		mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}
		text, _, err := s.rewritePostLinks(ctx, mapping, formatCommentText(reply.Author, reply.Text))
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		// Use PlanCommentAttachmentBatches to plan comment parts
		// GUID must be unique for each part: baseGUID_partIndex
		baseGUID := fmt.Sprintf("tgc%x_%x", comment.ID, post.VKGroupID)
		// For repairs, we need to determine replyTo based on whether this is a reply to another comment
		var replyTo int64
		if comment.TelegramReplyToID > 0 {
			// This is a reply - find parent's VK comment ID
			parentVKID, known, complete, err := repo.FindCommentParent(ctx, post.ID, comment.TelegramReplyToID)
			if err != nil {
				result = errors.Join(result, fmt.Errorf("find parent of comment %d: %w", comment.TelegramMessageID, err))
				continue
			}
			if !known || !complete {
				// Parent not found or partially migrated — skip reply link.
				// Requirement 8: do not publish without a complete parent.
				continue
			}
			replyTo = parentVKID
		}

		parts := PlanCommentAttachmentBatches(text, attachments, replyTo, baseGUID)

		// Check consistency BEFORE any edits. An extra VK comment (more IDs than
		// parts) is a genuine inconsistency — surface it as an error. When there
		// are fewer IDs than parts, create the missing VK comment parts below so
		// the edit loop can repair all batches of a partially-published comment.
		if len(vkCommentIDs) > len(parts) {
			result = errors.Join(result, fmt.Errorf("VK comment ID count (%d) exceeds parts count (%d) for comment %d", len(vkCommentIDs), len(parts), comment.TelegramMessageID))
			continue
		}

		// Track the initial count of saved VK comment IDs before creation.
		savedCount := len(vkCommentIDs)

		// Chronology guard: if some parts are missing, verify that no later
		// comment on the same post has already been published or carries
		// persisted VK IDs — doing so would mean this repair is stale.
		if savedCount < len(parts) {
			allComments, err := repo.GetAllByPostID(ctx, post.ID)
			if err != nil {
				result = errors.Join(result, fmt.Errorf("get comments for post %d during chronology guard: %w", post.ID, err))
				continue
			}

			curIdx := -1
			for i, c := range allComments {
				if c.ID == comment.ID {
					curIdx = i
					break
				}
			}
			if curIdx < 0 {
				result = errors.Join(result, fmt.Errorf("current comment %d not found in post comments during chronology guard", comment.TelegramMessageID))
				continue
			}

			blocked := false
			for _, later := range allComments[curIdx+1:] {
				if len(later.VKCommentIDs) > 0 {
					blocked = true
					break
				}
				if later.Status == domain.StatusCompleted {
					blocked = true
					break
				}
			}
			if blocked {
				result = errors.Join(result, fmt.Errorf("chronology guard: cannot repair comment %d — a later comment on the post is already published or has saved VK IDs", comment.TelegramMessageID))
				continue
			}
		}

		// Track part creation errors explicitly instead of relying on list length.
		// This prevents a false skipSaveAttachment when partial saves inflate the ID count.
		var partCreateErr error

		// Create new VK comment parts for batches that have no saved VK comment yet.
		if savedCount < len(parts) {
			newVKCommentIDs := make([]int64, savedCount)
			copy(newVKCommentIDs, vkCommentIDs)
			for i := savedCount; i < len(parts); i++ {
				part := parts[i]

				if len(part.Attachments) == 0 {
					continue
				}

				vkCommentID, err := s.vkClient.CreateComment(ctx, post.VKGroupID, post.VKPostID, part.ReplyToID, part.Text, part.GUID, part.Attachments...)
				if err != nil {
					partCreateErr = fmt.Errorf("create additional VK comment batch for comment %d: %w", comment.TelegramMessageID, err)
					result = errors.Join(result, partCreateErr)
					break
				}

				newVKCommentIDs = append(newVKCommentIDs, vkCommentID)

				// Persist each successfully created VK comment ID before creating the
				// next part, so a partial failure can resume without creating duplicates.
				if err := repo.SaveVKCommentIDs(context.WithoutCancel(ctx), comment.ID, newVKCommentIDs); err != nil {
					partCreateErr = fmt.Errorf("save VK comment IDs for repaired comment %d: %w", comment.TelegramMessageID, err)
					result = errors.Join(result, partCreateErr)
					break
				}

				vkCommentIDs = newVKCommentIDs
				s.log.Info("Created additional VK comment batch after repair",
					"telegram_comment_id", comment.TelegramMessageID,
					"vk_comment_id", vkCommentID,
					"batch_index", i)
			}
		}

		// If any part creation failed (fewer IDs than parts) or edit loop had errors, do not save attachments —
		// partial repairs would corrupt the comment state. This satisfies the requirement:
		// on CreateComment or SaveVKCommentIDs failure, skipSaveAttachment must prevent
		// calling SaveAttachment with the full attachment list (requirement #1).
		skipSaveAttachment := partCreateErr != nil || len(vkCommentIDs) < len(parts)

		// Limit edit loop to originally saved IDs when there was a partial failure.
		// Newly created VK comments without committed IDs should not receive edits
		// until the full repair succeeds (requirement: do not leave orphan state).
		editLimit := len(vkCommentIDs)
		if partCreateErr != nil {
			editLimit = savedCount
		}

		allEditsSucceeded := true
		for i := 0; i < editLimit; i++ {
			vkID := vkCommentIDs[i]
			part := parts[i]
			batch := part.Attachments

			if len(batch) == 0 {
				result = errors.Join(result, fmt.Errorf("empty batch at index %d for VK comment %d", i, vkID))
				allEditsSucceeded = false
				break
			}

			if err := s.vkClient.EditComment(ctx, post.VKGroupID, vkID, part.Text, batch...); err != nil {
				result = errors.Join(result, fmt.Errorf("repair VK comment %d: %w", vkID, err))
				allEditsSucceeded = false
				break
			}
		}

		// If any edit failed or part creation was incomplete, do not save to DB.
		// skipSaveAttachment covers requirement #1: never call SaveAttachment with
		// the full list when CreateComment or SaveVKCommentIDs fails — partial state
		// would corrupt the comment.
		if !allEditsSucceeded || skipSaveAttachment {
			continue
		}

		// Save the updated attachments back to DB (save full list, not truncated)
		result = errors.Join(result, repo.SaveAttachment(context.WithoutCancel(ctx), comment.ID, strings.Join(attachments, ",")))
	}
	return result
}

func telegramCommentParents(comments []telegram.Comment) map[int]int {
	messageIDs := make(map[int]struct{}, len(comments))
	for _, comment := range comments {
		messageIDs[comment.MessageID] = struct{}{}
	}
	parents := make(map[int]int)
	for _, comment := range comments {
		// Ответы на автофорвард поста и на недоступные сообщения остаются верхнеуровневыми.
		if _, ok := messageIDs[comment.ReplyToID]; ok && comment.ReplyToID != comment.MessageID {
			parents[comment.MessageID] = comment.ReplyToID
		}
	}
	return parents
}

// The input is in Telegram date order. A parent takes priority over its reply.
func orderCommentsByParent(comments []*domain.Comment) ([]*domain.Comment, error) {
	pending := make(map[int]*domain.Comment, len(comments))
	for _, comment := range comments {
		pending[comment.TelegramMessageID] = comment
	}
	ordered := make([]*domain.Comment, 0, len(comments))
	visiting := make(map[int]bool)
	var appendComment func(*domain.Comment) error
	appendComment = func(comment *domain.Comment) error {
		if comment == nil {
			return nil
		}
		id := comment.TelegramMessageID
		if pending[id] == nil {
			return nil
		}
		if visiting[id] {
			return fmt.Errorf("cyclic Telegram reply relationship at comment %d", id)
		}
		visiting[id] = true
		if err := appendComment(pending[comment.TelegramReplyToID]); err != nil {
			return err
		}
		delete(visiting, id)
		delete(pending, id)
		ordered = append(ordered, comment)
		return nil
	}
	for _, comment := range comments {
		if err := appendComment(comment); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

func formatCommentText(author telegram.CommentAuthor, text string) string {
	if author.Name == "" {
		return text
	}
	header := author.Name
	if author.Username != "" {
		header += " (@" + author.Username + ")"
	}
	if text == "" {
		return header
	}
	return header + ": «" + text + "»"
}

func commentPollText(text string, poll *telegram.Poll) string {
	var body strings.Builder
	if text != "" {
		body.WriteString(text)
		body.WriteString("\n\n")
	}
	fmt.Fprintf(&body, "Опрос: %s", poll.Question)
	for i, option := range poll.Options {
		fmt.Fprintf(&body, "\n%d. %s", i+1, option)
	}
	return body.String()
}

func (s *MigrationService) migratePost(ctx context.Context, post *domain.Post) error {
	if err := s.postRepo.MarkProcessing(ctx, post.ID); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}

	fail := func(err error) error {
		// Используем отдельный контекст: при shutdown статус всё равно нужно записать.
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if dbErr := s.postRepo.MarkFailed(saveCtx, post.ID, err.Error(), s.retryAfter(post.RetryCount+1)); dbErr != nil {
			s.log.Error("Failed to mark post failed", "post_id", post.ID, "error", dbErr)
		}
		s.log.Error("Failed to migrate post",
			"post_id", post.ID,
			"telegram_message_id", post.TelegramMessageID,
			"attempt", post.RetryCount+1,
			"max_attempts", s.cfg.RetryMaxAttempts,
			"error", err)
		return err
	}

	if post.VKPostID == 0 {
		id, edit, err := s.publishPost(ctx, post)
		if err != nil {
			return fail(err)
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := s.retryOperation(saveCtx, func() error {
			return s.postRepo.MarkPublished(saveCtx, post.ID, id, edit)
		}); err != nil {
			return fmt.Errorf("VK post %d was published but its ID could not be saved: %w", id, err)
		}
		post.VKPostID = id
	}

	ids, err := s.commentMessageIDs(ctx, post)
	if err != nil {
		return fail(err)
	}
	threads, err := s.tgClient.GetCommentThreads(ctx, post.TelegramChannelID, ids)
	if err != nil {
		return fail(fmt.Errorf("read discussion for post %d: %w", post.TelegramMessageID, err))
	}
	if thread := firstCommentThread(ids, threads); thread.MessageID != 0 {
		if err := s.storeComments(ctx, post.TelegramChannelID, post.ID, thread.MessageID); err != nil {
			return fail(err)
		}
	}
	if err := s.migrateComments(ctx, post, post.VKPostID, true, false); err != nil {
		return fail(fmt.Errorf("post comments are incomplete: %w", err))
	}

	if err := s.postRepo.MarkCompleted(ctx, post.ID, post.VKPostID); err != nil {
		return fail(fmt.Errorf("complete post: %w", err))
	}
	s.log.Info("Post migrated successfully", "post_id", post.ID,
		"telegram_message_id", post.TelegramMessageID, "vk_post_id", post.VKPostID)
	return nil
}

func (s *MigrationService) retryAfter(attempts int) *time.Time {
	if attempts < s.cfg.RetryMaxAttempts {
		return nil
	}
	next := time.Now().Add(5 * time.Minute)
	return &next
}

func (s *MigrationService) publishPost(ctx context.Context, post *domain.Post) (int64, *domain.PostLinkEdit, error) {
	if post.Text == "" && post.MediaCount == 0 && post.Poll == nil {
		return 0, nil, errors.New("unsupported Telegram post content")
	}
	var attachments []string
	err := s.retryOperation(ctx, func() error {
		var err error
		attachments, err = s.processMedia(ctx, post)
		return err
	})
	if err != nil {
		return 0, nil, fmt.Errorf("failed to process media: %w", err)
	}

	if post.Poll != nil {
		var pollAttachment string
		err := s.retryOperation(ctx, func() error {
			var err error
			pollAttachment, err = s.vkClient.CreatePoll(ctx, post.VKGroupID,
				post.Poll.Question, post.Poll.Options, post.Poll.AllowMultiple, post.Poll.Anonymous)
			return err
		})
		if err != nil {
			return 0, nil, fmt.Errorf("failed to create poll: %w", err)
		}
		attachments = append(attachments, pollAttachment)
	}

	if len(attachments) > vkMaxAttachments {
		return 0, nil, fmt.Errorf("post has %d attachments; VK allows %d", len(attachments), vkMaxAttachments)
	}

	if post.Text == "" && len(attachments) == 0 {
		return 0, nil, errors.New("nothing to publish: empty text and no attachments")
	}

	mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}
	text, unresolved, err := s.rewritePostLinks(ctx, mapping, post.Text)
	if err != nil {
		return 0, nil, err
	}
	guid := fmt.Sprintf("tg%x_%x", post.ID, post.VKGroupID)
	var vkPostID int64
	err = s.retryOperation(ctx, func() error {
		var err error
		vkPostID, err = s.vkClient.CreatePost(ctx, post.VKGroupID, text, attachments, guid, post.Carousel)
		return err
	})
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create VK post: %w", err)
	}

	var edit *domain.PostLinkEdit
	if unresolved {
		edit = &domain.PostLinkEdit{OriginalText: post.Text, SentText: text, Attachments: attachments, Carousel: post.Carousel}
	}
	return vkPostID, edit, nil
}

func (s *MigrationService) retryOperation(ctx context.Context, operation func() error) error {
	maxAttempts := s.cfg.RetryMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	delay := time.Duration(s.cfg.RetryInitialDelay) * time.Second

	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err = operation(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == maxAttempts {
			break
		}

		s.log.Warn("Operation failed, retrying",
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"delay", delay.String(),
			"error", err)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2 // Exponential backoff
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
	}

	return fmt.Errorf("max retry attempts reached: %w", err)
}

// processMedia загружает все медиа поста в VK. Уже загруженные медиа переиспользуются.
// Если хотя бы одно медиа не загрузилось — возвращается ошибка, чтобы пост не ушёл без вложений.
func (s *MigrationService) processMedia(ctx context.Context, post *domain.Post) ([]string, error) {
	mediaList, err := s.mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get media: %w", err)
	}
	if post.MediaCount > len(mediaList) {
		return nil, fmt.Errorf("post has %d of %d Telegram attachments in the database", len(mediaList), post.MediaCount)
	}

	var attachments []string

	for _, media := range mediaList {
		animationAsWallVideo := strings.TrimSpace(post.Text) == "" &&
			(media.TelegramFileType == domain.MediaTypeAnimation || media.TelegramFileType == domain.MediaTypeTGS)
		if media.Status == domain.StatusCompleted && media.VKAttachmentID != "" &&
			(!animationAsWallVideo || media.VKAttachmentType == domain.MediaTypeVideo) {
			attachments = append(attachments, media.VKAttachmentType+media.VKAttachmentID)
			continue
		}

		file, err := s.tgClient.DownloadMedia(ctx, post.TelegramChannelID, media.TelegramMessageID, media.TelegramMediaIndex, s.cfg.MaxFileSizeBytes())
		if err != nil {
			s.mediaRepo.UpdateStatus(ctx, media.ID, domain.StatusFailed, err.Error())
			return nil, fmt.Errorf("download media %d (message %d): %w", media.ID, media.TelegramMessageID, err)
		}

		if animationAsWallVideo {
			if file.Type == domain.MediaTypeTGS {
				file.Data, err = tgsAsGIF(ctx, file.Data)
				if err != nil {
					return nil, err
				}
			}
			if http.DetectContentType(file.Data) != "video/mp4" {
				file.Data, err = animationAsMP4(ctx, file.Data)
				if err != nil {
					return nil, fmt.Errorf("convert animation %d to MP4: %w", media.ID, err)
				}
			}
			file.Type = domain.MediaTypeVideo
			file.FileName = mediaFileName(file.FileName, ".mp4")
		}
		vkAttachmentType, vkAttachmentID, err := s.uploadMedia(ctx, post.VKGroupID, file)
		if err != nil {
			s.mediaRepo.UpdateStatus(ctx, media.ID, domain.StatusFailed, err.Error())
			return nil, fmt.Errorf("upload media %d (%s) to VK: %w", media.ID, media.TelegramFileType, err)
		}

		if err := s.mediaRepo.MarkUploaded(ctx, media.ID, vkAttachmentType, vkAttachmentID); err != nil {
			s.log.Error("Failed to mark media uploaded",
				"media_id", media.ID,
				"error", err)
		}

		attachments = append(attachments, vkAttachmentType+vkAttachmentID)

		s.log.Info("Media uploaded",
			"media_id", media.ID,
			"vk_attachment", vkAttachmentType+vkAttachmentID)
	}

	return attachments, nil
}

func (s *MigrationService) uploadMedia(ctx context.Context, groupID int64, file *telegram.DownloadedFile) (string, string, error) {
	switch vkUploadMediaType(file.Type, file.Data) {
	case domain.MediaTypePhoto:
		return s.vkClient.UploadPhoto(ctx, groupID, file.Data, file.FileName)
	case "webp":
		data, err := webPAsPNG(ctx, file.Data)
		if err != nil {
			return "", "", fmt.Errorf("convert WebP image: %w", err)
		}
		return s.vkClient.UploadPhoto(ctx, groupID, data, mediaFileName(file.FileName, ".png"))
	case domain.MediaTypeVideo:
		return s.vkClient.UploadVideo(ctx, groupID, file.Data, file.FileName)
	case domain.MediaTypeTGS:
		gif, err := tgsAsGIF(ctx, file.Data)
		if err != nil {
			return "", "", err
		}
		return s.vkClient.UploadDocument(ctx, groupID, gif, mediaFileName(file.FileName, ".gif"))
	case domain.MediaTypeAnimation:
		gif := file.Data
		if http.DetectContentType(gif) != "image/gif" {
			var err error
			gif, err = animationAsGIF(ctx, file.Data, file.MimeType == "video/webm")
			if err != nil {
				return "", "", fmt.Errorf("convert Telegram animation to GIF: %w", err)
			}
		}
		return s.vkClient.UploadDocument(ctx, groupID, gif, mediaFileName(file.FileName, ".gif"))
	case domain.MediaTypeDocument:
		return s.vkClient.UploadDocument(ctx, groupID, file.Data, file.FileName)
	case domain.MediaTypeAudio:
		mp3 := file.Data
		if http.DetectContentType(mp3) != "audio/mpeg" {
			var err error
			mp3, err = audioAsMP3(ctx, file.Data)
			if err != nil {
				return "", "", fmt.Errorf("convert audio to MP3: %w", err)
			}
		}
		kind, id, err := s.uploadAudioDocument(ctx, groupID, mp3, mediaFileName(file.FileName, ".mp3"))
		if vk.IsDocumentFormatRejected(err) {
			m4a, convertErr := audioAsM4A(ctx, file.Data)
			if convertErr != nil {
				return "", "", errors.Join(err, fmt.Errorf("convert audio to M4A: %w", convertErr))
			}
			kind, id, err = s.uploadAudioDocument(ctx, groupID, m4a, mediaFileName(file.FileName, ".m4a"))
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, vk.ErrDocumentUploadDenied) && !vk.IsDocumentFormatRejected(err) {
			return kind, id, err
		}
		data, convertErr := audioAsVideo(ctx, file.Data)
		if convertErr != nil {
			return "", "", errors.Join(err, fmt.Errorf("convert audio to MP4: %w", convertErr))
		}
		return s.vkClient.UploadVideo(ctx, groupID, data, mediaFileName(file.FileName, ".mp4"))
	default:
		return "", "", fmt.Errorf("unsupported media type: %s", file.Type)
	}
}

func (s *MigrationService) uploadAudioDocument(ctx context.Context, groupID int64, data []byte, name string) (string, string, error) {
	uploadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return s.vkClient.UploadDocument(uploadCtx, groupID, data, name)
}

func vkUploadMediaType(mediaType string, data []byte) string {
	if mediaType == domain.MediaTypeDocument || mediaType == domain.MediaTypePhoto {
		switch http.DetectContentType(data) {
		case "image/jpeg", "image/png":
			return domain.MediaTypePhoto
		case "image/webp":
			return "webp"
		}
	}
	return mediaType
}

func (s *MigrationService) migrateComments(ctx context.Context, post *domain.Post, vkPostID int64, respectCooldown bool, includeCompleted bool) error {
	repo, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return fmt.Errorf("lock comments for post %d: %w", post.ID, err)
	}
	defer unlock()
	var comments []*domain.Comment
	if includeCompleted {
		comments, err = repo.GetAllByPostID(ctx, post.ID)
	} else {
		comments, err = repo.GetPendingByPostID(ctx, post.ID)
	}
	if err != nil {
		return fmt.Errorf("failed to get comments: %w", err)
	}

	comments, err = orderCommentsByParent(comments)
	if err != nil {
		return err
	}
	for _, comment := range comments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if respectCooldown && comment.RetryAfter != nil && time.Now().Before(*comment.RetryAfter) {
			return fmt.Errorf("Telegram comment %d retry scheduled for %s: %s",
				comment.TelegramMessageID, comment.RetryAfter.Format(time.RFC3339), comment.ErrorMessage)
		}
		guid := fmt.Sprintf("tgc%x_%x", comment.ID, post.VKGroupID)

		var replyToVKID int64
		if comment.TelegramReplyToID > 0 {
			var known, complete bool
			replyToVKID, known, complete, err = repo.FindCommentParent(ctx, post.ID, comment.TelegramReplyToID)
			if err != nil {
				return fmt.Errorf("find parent of Telegram comment %d: %w", comment.TelegramMessageID, err)
			}
			if !known || !complete {
				return fmt.Errorf("Telegram comment %d is waiting for parent %d", comment.TelegramMessageID, comment.TelegramReplyToID)
			}
		}

		mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}
		text, unresolved, err := s.rewritePostLinks(ctx, mapping, comment.Text)
		if err != nil {
			return err
		}
		var vkCommentID int64
		var vkCommentIDs []int64
		var edit *domain.PostLinkEdit

		// Load already published VK comment IDs for this comment (if any)
		if len(comment.VKCommentIDs) > 0 {
			vkCommentIDs = make([]int64, len(comment.VKCommentIDs))
			copy(vkCommentIDs, comment.VKCommentIDs)
		}

		err = s.retryOperation(ctx, func() error {
			attachments, err := s.commentAttachments(ctx, repo, post, comment)
			if err != nil {
				return err
			}
			ready, links, err := s.vkClient.PrepareCommentVideos(ctx, attachments)
			if err != nil {
				return err
			}
			message := commentTextWithVideoLinks(text, links)
			edit = nil
			if unresolved || links != "" {
				edit = &domain.PostLinkEdit{OriginalText: comment.Text, SentText: message, Attachments: ready}
				if links != "" {
					edit.VideoAttachments = attachments
				}
			}

			// VK API allows max 2 attachments per comment, so we need to batch them
			totalAttachments := len(ready)
			numBatches := (totalAttachments + vkMaxAttachmentsPerComment - 1) / vkMaxAttachmentsPerComment
			if numBatches > 1 {
				s.log.Info("Batching comment attachments due to VK limit",
					"telegram_comment_id", comment.ID,
					"total_attachments", totalAttachments,
					"batches", numBatches)
			}

			// Handle text-only comments (no attachments) - must publish at least once
			if totalAttachments == 0 {
				// Check if this text-only comment was already published
				if len(vkCommentIDs) == 0 {
					vkCommentID, err := s.vkClient.CreateComment(ctx, post.VKGroupID, vkPostID, replyToVKID, message, guid)
					if err != nil {
						return err
					}
					vkCommentIDs = []int64{vkCommentID}
					s.log.Info("Text-only comment migrated",
						"telegram_comment_id", comment.ID,
						"vk_comment_id", vkCommentID)

					// Save VK comment ID for text-only comment
					if err := repo.SaveVKCommentIDs(context.WithoutCancel(ctx), comment.ID, vkCommentIDs); err != nil {
						return fmt.Errorf("save VK comment ID for text-only comment %d: %w", comment.ID, err)
					}
				}
			} else {
				// Use PlanCommentAttachmentBatches to plan comment parts
				// GUID must be unique for each part: baseGUID_partIndex
				baseGUID := fmt.Sprintf("tgc%x_%x", comment.ID, post.VKGroupID)
				parts := PlanCommentAttachmentBatches(message, ready, replyToVKID, baseGUID)

				// Publish only missing batches (skip already published ones)
				for partIdx := len(vkCommentIDs); partIdx < len(parts); partIdx++ {
					part := parts[partIdx]

					if len(part.Attachments) == 0 {
						// Should not happen, but skip empty batches
						continue
					}

					vkCommentID, err := s.vkClient.CreateComment(ctx, post.VKGroupID, vkPostID, part.ReplyToID, part.Text, part.GUID, part.Attachments...)
					if err != nil {
						return fmt.Errorf("create VK comment part %d (GUID %s): %w", partIdx, part.GUID, err)
					}
					vkCommentIDs = append(vkCommentIDs, vkCommentID)

					if numBatches > 1 {
						s.log.Info("Created VK comment batch",
							"telegram_comment_id", comment.ID,
							"vk_comment_id", vkCommentID,
							"part_index", partIdx,
							"attachments_count", len(part.Attachments),
							"has_text", part.Text != "",
							"is_reply", part.ReplyToID != 0)
					}

					// Save progress after each batch
					if err := repo.SaveVKCommentIDs(context.WithoutCancel(ctx), comment.ID, vkCommentIDs); err != nil {
						return fmt.Errorf("save VK comment IDs for comment %d: %w", comment.ID, err)
					}
				}
			}

			// Use first VK comment ID for backward compatibility
			if len(vkCommentIDs) > 0 {
				vkCommentID = vkCommentIDs[0]
			}
			return nil
		})
		if err != nil {
			return errors.Join(fmt.Errorf("migrate comment %d: %w", comment.ID, err),
				repo.MarkFailed(ctx, comment.ID, err.Error(), s.retryAfter(comment.RetryCount+1)))
		}

		if err := repo.MarkCompleted(context.WithoutCancel(ctx), comment.ID, vkCommentID, edit, vkCommentIDs); err != nil {
			return fmt.Errorf("save published VK comment %d: %w", vkCommentID, err)
		}

		s.log.Info("Comment migrated",
			"comment_id", comment.ID,
			"vk_comment_ids", vkCommentIDs)
	}

	return nil
}

func (s *MigrationService) commentAttachments(ctx context.Context, repo commentRepository, post *domain.Post, comment *domain.Comment) ([]string, error) {
	if comment.TelegramMediaThreadID == 0 {
		return nil, nil
	}
	if comment.VKAttachment != "" {
		attachments := strings.Split(comment.VKAttachment, ",")
		// Convert stored attachment format to comment-friendly format
		for i, att := range attachments {
			attachments[i] = commentAttachmentFormat(att)
		}
		return attachments, nil
	}
	ids := comment.TelegramAlbumIDs
	if len(ids) == 0 {
		ids = []int{comment.TelegramMessageID}
	}
	var attachments []string
	for _, id := range ids {
		err := s.tgClient.DownloadCommentAttachments(ctx, post.TelegramChannelID, comment.TelegramMediaThreadID,
			id, vkMaxAttachments-len(attachments), s.cfg.MaxFileSizeBytes(), func(file *telegram.DownloadedFile) error {
				kind, id, err := s.uploadMedia(ctx, post.VKGroupID, file)
				if err != nil {
					return fmt.Errorf("upload comment media (%s): %w", file.Type, err)
				}
				// id from uploadMedia is "{owner}_{id}" format. For comments, video attachments need "video-{owner}_{id}"
				// Use commentAttachmentFormat to properly convert the attachment format
				attachment := kind + id
				if kind == "video" {
					attachment = commentAttachmentFormat(attachment)
				}
				attachments = append(attachments, attachment)
				return nil
			})
		if err != nil {
			// If comment has no downloadable media, skip it (return empty attachments)
			if strings.Contains(err.Error(), "has 0 downloadable attachments") {
				return nil, nil
			}
			return nil, err
		}
	}
	value := strings.Join(attachments, ",")
	if err := repo.SaveAttachment(ctx, comment.ID, value); err != nil {
		return nil, fmt.Errorf("save comment attachments: %w", err)
	}
	comment.VKAttachment = value
	return attachments, nil
}
