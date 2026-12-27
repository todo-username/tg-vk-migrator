package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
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
	commentCheckBatchSize      = 100
	commentCheckBudget         = 30 * time.Second
)

type CommentAttachmentPartInfo struct {
	PartIndex       int
	AttachmentStart int
	Attachments     []string
	GUID            string
	ReplyToID       int64
	Text            string // Подпись и, в первой части, исходный текст
}

// PlanCommentAttachmentBatches делит вложения на части, сохраняя связь ответа у каждой части.
func PlanCommentAttachmentBatches(header, text string, attachments []string, replyToID int64, baseGUID string) []CommentAttachmentPartInfo {
	batches := slices.Collect(slices.Chunk(attachments, vkMaxAttachmentsPerComment))
	if len(batches) == 0 {
		batches = [][]string{nil}
	}

	return planCommentParts(header, text, batches, replyToID, baseGUID)
}

func planCommentParts(header, text string, batches [][]string, replyToID int64, baseGUID string) []CommentAttachmentPartInfo {
	var parts []CommentAttachmentPartInfo
	start := 0
	for index, batch := range batches {
		partText := header
		if index == 0 {
			partText = commentTextWithHeader(header, text)
		}

		parts = append(parts, CommentAttachmentPartInfo{
			PartIndex: index, AttachmentStart: start, GUID: fmt.Sprintf("%s_%d", baseGUID, index), ReplyToID: replyToID,
			Text: partText, Attachments: batch,
		})
		start += len(batch)
	}

	return parts
}

func commentTextWithHeader(header, text string) string {
	if header == "" {
		return text
	}

	if text == "" {
		return header
	}

	return header + "\n" + text
}

// commentAttachmentFormat принимает старые ID видео без префикса, сохраняя владельца VK.
func commentAttachmentFormat(attachment string) string {
	owner, _, ok := strings.Cut(attachment, "_")
	if ownerID, err := strconv.ParseInt(owner, 10, 64); ok && err == nil && ownerID != 0 {
		return "video" + attachment
	}

	return attachment
}

type commentRepository = repository.CommentRepositoryInterface

type VKClient interface {
	CreatePost(ctx context.Context, groupID int64, text string, attachments []string, guid string, carousel bool) (int64, error)
	EditPostText(ctx context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error
	CreateComment(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error)
	VerifyCommentTarget(ctx context.Context, groupID, postID, commentID int64) error
	VerifyComment(ctx context.Context, groupID, postID, commentID int64, expected ...string) error
	RestoreCommentAttachments(ctx context.Context, groupID, postID, commentID int64, previousText, text string, attachments ...string) error
	EditComment(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error
	UploadCommentPhoto(ctx context.Context, groupID int64, data []byte, name string) (string, string, domain.CommentPhotoReceipt, error)
	UploadPhoto(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadVideo(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadWallGIF(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	DocumentAccessKey(ctx context.Context, id string) (string, error)
	UploadDocument(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	CreatePoll(ctx context.Context, groupID int64, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) (string, error)
	CheckPoll(ctx context.Context, groupID int64, attachment string, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) error
	VerifyWallPoll(ctx context.Context, groupID, postID int64, attachment string) error
	PrepareCommentVideos(ctx context.Context, attachments []string) ([]string, error)
	CheckCommentVideos(ctx context.Context, attachments, published []string) ([]string, error)
	CommentWithOnlyVideoLink(ctx context.Context, groupID, commentID int64, videoID string) (string, string, error)
	UploadStoryMedia(ctx context.Context, groupID int64, data []byte, video bool) (string, error)
	PublishStory(ctx context.Context, groupID int64, uploadResult string) (int64, error)
	SetGroupAvatar(ctx context.Context, groupID int64, image []byte) error
	SetChatAvatar(ctx context.Context, chatID int64, image []byte) error
	CheckWallVideo(ctx context.Context, attachment string, wait bool) (string, error)
	CheckWallPost(ctx context.Context, groupID, postID int64) error
}

type mediaRepository interface {
	SaveDocumentAccessKey(ctx context.Context, mediaID int64, oldID, newID string) error
	SaveMediaVideoReservation(context.Context, int64, string) error
	BeginMediaUpload(context.Context, int64, string, string) error
	CancelMediaUpload(context.Context, int64) error
	GetByPostID(context.Context, int64) ([]*domain.Media, error)
	UpdateStatus(context.Context, int64, string, string) error
	MarkUploaded(context.Context, int64, string, string) error
}

type commentThreadSnapshot struct {
	thread telegram.CommentThread
	until  time.Time
}

type MigrationService struct {
	commentThreadSnapshots sync.Map
	documentJournal        *DocumentJournal
	historicalLinks        historicalLinkGate
	tgClient               TelegramDownloader
	vkClient               VKClient
	postRepo               *repository.PostRepository
	mediaRepo              mediaRepository
	commentRepo            commentRepository
	storyRepo              storyRepository
	avatarRepo             avatarRepository
	cfg                    *config.Config
	log                    logger.Logger
}

type TelegramDownloader interface {
	DownloadCommentMedia(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error)
	PostMediaDownloader(channelID int64, messageIDs []int) func(context.Context, int, int, int64) (*telegram.DownloadedFile, error)
	GetComments(ctx context.Context, channelID int64, messageID int) ([]telegram.Comment, error)
	LinkedDiscussionID(ctx context.Context, channelID int64) (int64, error)
	GetDiscussionAlbum(ctx context.Context, channelID int64, threadID int) (telegram.DiscussionAlbum, error)
	GetCommentThreads(ctx context.Context, channelID int64, messageIDs []int) (map[int]telegram.CommentThread, error)
	GetChannelHistory(ctx context.Context, channelID int64, minID int) ([]telegram.Message, error)
	VisitCommentAttachments(ctx context.Context, channelID int64, threadID, commentID, limit int, maxSize int64, visit func(func() (*telegram.DownloadedFile, error)) error) error
	DownloadAvatar(ctx context.Context, avatar *telegram.Avatar) ([]byte, error)
	ChannelAvatar(ctx context.Context, channelID int64) (*telegram.Avatar, error)
	ChatAvatar(ctx context.Context, chatID int64) (*telegram.Avatar, error)
	ChannelHasUsername(channelID int64, username string) bool
	ChannelUsername(channelID int64) string
	StoryIDs(ctx context.Context, channelID int64) ([]int, error)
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
	if blocked, err := s.postRepo.HasPendingDocumentSave(ctx, mapping.TelegramChannelID, mapping.VKGroupID); err != nil || blocked {
		if s.cfg.VKRepairHistoricalLinks {
			s.historicalLinks.setIdle(mapping.TelegramChannelID, false)
		}

		return err
	}

	s.log.Info("Starting channel migration",
		"telegram_channel_id", mapping.TelegramChannelID,
		"vk_group_id", mapping.VKGroupID)

	// Пока первый пост заблокирован, откладываем чтение истории до окончания паузы или устранения подтверждённого отказа.
	head, err := s.postRepo.GetNextPost(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
	if s.cfg.VKRepairHistoricalLinks && (head != nil || err != nil) {
		s.historicalLinks.setIdle(mapping.TelegramChannelID, false)
	}

	if err != nil {
		return err
	}

	if head != nil && head.Status == domain.StatusFailed && !slices.ContainsFunc(s.cfg.ExistingPosts, func(link config.ExistingPost) bool {
		return link.TelegramChannelID == mapping.TelegramChannelID && link.VKGroupID == mapping.VKGroupID &&
			link.TelegramMessageID == head.TelegramMessageID
	}) {
		if head.RetryAfter != nil && time.Now().Before(*head.RetryAfter) {
			return &PostError{PostID: head.ID, Err: fmt.Errorf("post retry scheduled for %s: %s", head.RetryAfter.Format(time.RFC3339), head.ErrorMessage)}
		}

		if head.VKPostID == 0 {
			rejected, err := s.postRepo.HasOversizedMedia(ctx, head.ID)
			if err != nil {
				return err
			}

			if rejected {
				return &PostError{PostID: head.ID, Err: vk.ErrDocumentTooLarge}
			}
		}
	}

	if err := s.fetchAndStorePosts(ctx, mapping); err != nil {
		if s.cfg.VKRepairHistoricalLinks {
			s.historicalLinks.setIdle(mapping.TelegramChannelID, false)
		}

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
		"skipped", stats[domain.StatusSkipped],
		"excluded_media", stats["excluded_media"])

	for i := 0; i < s.cfg.BatchSize; i++ {
		post, err := s.postRepo.GetNextPost(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
		if err != nil {
			return err
		}

		if post == nil {
			if s.cfg.VKRepairHistoricalLinks {
				s.historicalLinks.setIdle(mapping.TelegramChannelID, true)
			}

			return nil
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
		if s.cfg != nil && s.cfg.VKRepairHistoricalLinks {
			s.historicalLinks.setIdle(mapping.TelegramChannelID, false)
		}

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
			ReplyTargets:      postReplyTargets(mapping.TelegramChannelID, group),
			PreviewURL:        singlePreviewURL(group),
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
					Question:         msg.Poll.Question,
					Options:          msg.Poll.Options,
					AllowMultiple:    msg.Poll.AllowMultiple,
					Anonymous:        msg.Poll.Anonymous,
					RevotingDisabled: msg.Poll.RevotingDisabled,
					Quiz:             msg.Poll.Quiz,
					EndDate:          msg.Poll.EndDate,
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

	if post.CommentMode == domain.CommentModeNone {
		saved, err := s.commentRepo.GetAllByPostID(ctx, post.ID)
		if err != nil {
			return err
		}

		if !slices.ContainsFunc(saved, func(comment *domain.Comment) bool {
			return comment.Status == domain.StatusCompleted && comment.VKCommentID > 0
		}) {
			return nil
		}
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

		if err := s.storeCommentReplies(ctx, post, messageIDs, thread.MessageID, replies, force); err != nil {
			if post.CommentMode == domain.CommentModeDiscussion {
				return errors.Join(err, s.repairCommentAnimations(ctx, post, thread.MessageID, replies))
			}

			return err
		}

		repairErr = s.repairCommentAnimations(ctx, post, thread.MessageID, replies)
	}

	return errors.Join(repairErr, s.migrateComments(ctx, post, post.VKPostID, !force, true))
}

func (s *MigrationService) SyncComments(ctx context.Context, mapping domain.ChannelMapping) error {
	return s.syncComments(ctx, mapping, time.Now().Add(commentCheckBudget))
}

func (s *MigrationService) syncComments(ctx context.Context, mapping domain.ChannelMapping, deadline time.Time) error {
	if blocked, err := s.postRepo.HasPendingDocumentSave(ctx, mapping.TelegramChannelID, mapping.VKGroupID); err != nil || blocked {
		return err
	}

	channelID := mapping.TelegramChannelID
	posts, err := s.postRepo.GetPostsForCommentCheck(ctx, channelID, mapping.VKGroupID, commentCheckBatchSize)
	if err != nil || len(posts) == 0 {
		return err
	}

	postMessageIDs := make([][]int, len(posts))
	var allMessageIDs []int
	cached := make(map[int64]commentThreadSnapshot)
	if previous, ok := s.commentThreadSnapshots.LoadAndDelete(mapping); ok {
		cached = previous.(map[int64]commentThreadSnapshot)
	}
	snapshots := make(map[int64]commentThreadSnapshot)
	defer func() {
		if len(snapshots) > 0 {
			s.commentThreadSnapshots.Store(mapping, snapshots)
		}
	}()
	var result error
	for i, post := range posts {
		ids, err := s.commentMessageIDs(ctx, &post.Post)
		if err != nil {
			result = errors.Join(result, err, s.postRepo.RecordCommentCheck(ctx, post.ID, post.ReplyCount, post.LastReplyID, post.RepliesChecked, false))
			continue
		}
		postMessageIDs[i] = ids
		if snapshot, ok := cached[post.ID]; ok && time.Now().Before(snapshot.until) {
			snapshots[post.ID] = snapshot
		} else {
			allMessageIDs = append(allMessageIDs, ids...)
		}
	}

	var threads map[int]telegram.CommentThread
	if len(allMessageIDs) != 0 {
		threads, err = s.tgClient.GetCommentThreads(telegram.WithCommentThreadSource(ctx, true), channelID, allMessageIDs)
		if err != nil {
			return errors.Join(result, err)
		}
	}

	// Сохраняем метаданные отложенных постов до следующего прохода без повторного RPC.
	until := time.Now().Add(time.Minute)
	for i, ids := range postMessageIDs {
		if _, ok := snapshots[posts[i].ID]; !ok && len(ids) != 0 {
			snapshots[posts[i].ID] = commentThreadSnapshot{firstCommentThread(ids, threads), until}
		}
	}

	processed := 0
	for i, ids := range postMessageIDs {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}

		// Даём ход и фоновому кандидату, даже если приоритетный пост исчерпал бюджет.
		if processed >= 2 && !time.Now().Before(deadline) {
			break
		}

		if len(ids) == 0 {
			continue
		}

		processed++
		snapshot := snapshots[posts[i].ID]
		delete(snapshots, posts[i].ID)
		err := s.syncPostComments(ctx, &posts[i], ids, snapshot.thread)
		result = errors.Join(result, err)
		if errors.Is(err, vk.ErrCaptchaRequired) {
			break
		}
	}

	return result
}

func (s *MigrationService) syncPostComments(ctx context.Context, post *repository.PostCommentCheck, ids []int, thread telegram.CommentThread) error {
	needsRead := thread.MessageID != 0 && (post.NeedsFullRead || !post.RepliesChecked ||
		thread.ReplyCount != post.ReplyCount || thread.LastReplyID != post.LastReplyID)

	var readErr error
	if needsRead {
		readErr = s.storeComments(ctx, &post.Post, ids, thread.MessageID)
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
		if item.TelegramMessageID > post.TelegramMessageID && !slices.Contains(ids, item.TelegramMessageID) {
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

func (s *MigrationService) storeComments(ctx context.Context, post *domain.Post, ids []int, messageID int) error {
	replies, err := s.tgClient.GetComments(ctx, post.TelegramChannelID, messageID)
	if err != nil {
		return fmt.Errorf("fetch comments for Telegram message %d: %w", messageID, err)
	}

	return s.storeCommentReplies(ctx, post, ids, messageID, replies, false)
}

func (s *MigrationService) storeCommentReplies(ctx context.Context, post *domain.Post, ids []int, messageID int, replies []telegram.Comment, force bool) error {
	if post.CommentMode == domain.CommentModeNone {
		return nil
	}

	if post.CommentMode == domain.CommentModeDiscussion {
		var err error
		replies, err = s.discussionComments(ctx, post.TelegramChannelID, ids, replies)
		if err != nil {
			return err
		}
	}

	targets := s.postAlbumReplyTargets(ctx, post, ids, messageID, replies)
	if err := s.storeCommentAlbums(ctx, post.ID, messageID, replies, targets, force); err != nil {
		return err
	}
	s.log.Info("Telegram comments found", "post_id", post.ID, "count", len(replies))

	return nil
}

func (s *MigrationService) repairCommentAnimations(ctx context.Context, post *domain.Post, threadID int, replies []telegram.Comment) error {
	repo, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return err
	}
	defer unlock()

	type sourceAttachment struct {
		reply telegram.Comment
		media telegram.Media
	}
	var candidates []sourceAttachment
	byMessage := make(map[int][]telegram.Media, len(replies))

	for _, reply := range replies {
		byMessage[reply.MessageID] = reply.Media
		for _, media := range reply.Media {
			candidates = append(candidates, sourceAttachment{reply, media})
		}
	}

	var result error
	for _, source := range candidates {
		reply, media := source.reply, source.media
		var previousType string
		switch media.Type {
		case domain.MediaTypeAnimation:
			previousType = "video"
		case domain.MediaTypeVideo:
			previousType = "video"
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

		if comment.VKPublicationPending {
			return errors.Join(result, fmt.Errorf("comment %d has an unresolved VK publication", comment.TelegramMessageID))
		}

		var original []string
		if comment.VKAttachment != "" {
			original = strings.Split(comment.VKAttachment, ",")
		}
		fullAttachments := slices.Clone(original)

		if comment.VKRepairAttachment != "" {
			fullAttachments = strings.Split(comment.VKRepairAttachment, ",")
		}

		position, err := commentMediaPosition(comment, byMessage, reply.MessageID, media.Index, len(fullAttachments))
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		if position >= len(fullAttachments) {
			result = errors.Join(result, fmt.Errorf("attachment %d is missing from saved layout for comment %d", position, comment.ID))
			continue
		}

		if media.Type == domain.MediaTypeVideo {
			// Сохранённый план восстановления требуется выполнить целиком.
			if comment.VKRepairAttachment != "" {
				position = -1
			}

			result = errors.Join(result, s.repairRoundVideoAttachments(ctx, repo, post, comment, position))
			continue
		}

		if comment.VKRepairAttachment == "" {
			if (len(comment.TelegramAlbumIDs) > 0 || len(reply.Media) > 1) &&
				!strings.HasPrefix(fullAttachments[position], previousType) {
				continue
			}

			var replacement string
			err = s.retryOperation(ctx, func() error {
				slot := fmt.Sprintf("repair:%d:%d", reply.MessageID, media.Index)

				var err error
				replacement, err = repo.CommentMediaUpload(ctx, comment.ID, slot)
				if err != nil || replacement != "" {
					return err
				}

				if reply.MessageID == comment.TelegramMessageID && media.Index == 0 {
					// В старых версиях восстановления могло резервироваться только первое вложение основного сообщения.
					replacement, err = repo.CommentMediaUpload(ctx, comment.ID, "repair")
					if err != nil || replacement != "" {
						return err
					}
				}

				file, err := s.downloadRepairMedia(ctx, post, threadID, reply, media.Index)
				if err != nil {
					return err
				}

				replacement, err = s.commentMediaAttachment(ctx, repo, post.VKGroupID, comment.ID, slot, func() (*telegram.DownloadedFile, error) {
					return prepareUploadPhoto(ctx, file)
				})

				return err
			})
			if err != nil {
				result = errors.Join(result, fmt.Errorf("upload animation for Telegram comment %d: %w", reply.MessageID, err))
				continue
			}
			fullAttachments[position] = replacement
		}

		vkCommentIDs := comment.VKCommentIDs
		if len(vkCommentIDs) == 0 {
			vkCommentIDs = []int64{comment.VKCommentID}
		}

		attachments, err := s.vkClient.PrepareCommentVideos(ctx, fullAttachments)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("prepare comment videos for VK comment %d: %w", comment.TelegramMessageID, err))
			continue
		}

		if len(attachments) != len(fullAttachments) {
			result = errors.Join(result, fmt.Errorf("VK did not return all attachable media for comment %d", comment.TelegramMessageID))
			continue
		}

		mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}

		replyContext := commentReplyContext(comment.ReplyContext)
		text, unresolved, err := s.renderSavedCommentText(ctx, mapping, post.VKPostID, vkCommentIDs[0], comment.Text, replyContext)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		baseGUID := commentPublicationGUID(post.VKGroupID, post.VKPostID, comment)

		var replyTo int64
		if comment.TelegramReplyToID > 0 {
			parentVKID, known, complete, err := repo.FindCommentParent(ctx, post.ID, comment.TelegramReplyToID)
			if err != nil {
				result = errors.Join(result, fmt.Errorf("find parent of comment %d: %w", comment.TelegramMessageID, err))
				continue
			}

			if !known || !complete {
				// Если родитель отсутствует или перенесён частично, нативная ссылка недоступна.
				continue
			}

			replyTo = parentVKID
		}

		parts, err := plannedCommentParts(ctx, repo, comment.ID, comment.TelegramHeader, text, attachments, replyTo, baseGUID)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		photoCtx, err := commentPhotoContext(ctx, repo, comment.ID, attachments)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		if len(vkCommentIDs) > len(parts) {
			result = errors.Join(result, fmt.Errorf("VK comment ID count (%d) exceeds parts count (%d) for comment %d", len(vkCommentIDs), len(parts), comment.TelegramMessageID))
			continue
		}

		savedCount := len(vkCommentIDs)
		canPublishParts := commentPublicationAllowed(post, comment)

		if canPublishParts && savedCount < len(parts) {
			if err := checkCommentChronology(ctx, repo, post.ID, comment); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}

		if comment.VKRepairAttachment == "" {
			if err := repo.SaveRepairAttachment(ctx, comment.ID, strings.Join(attachments, ",")); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}

		// Отдельно фиксируем ошибки создания частей: после частичного сохранения число ID может создавать ложное впечатление, что все операции прошли.
		var partCreateErr error

		if canPublishParts && savedCount < len(parts) {
			newVKCommentIDs := make([]int64, savedCount)
			copy(newVKCommentIDs, vkCommentIDs)

			for i := savedCount; i < len(parts); i++ {
				part := parts[i]
				if post.CommentMode == domain.CommentModeDiscussion && i > 0 {
					part.ReplyToID = 0
				}

				if len(part.Attachments) == 0 {
					continue
				}

				newVKCommentIDs, err = s.createCommentPart(photoCtx, repo, post.VKGroupID, post.VKPostID, comment, part, newVKCommentIDs)
				if err != nil {
					partCreateErr = err
					result = errors.Join(result, err)
					break
				}
				vkCommentID := newVKCommentIDs[len(newVKCommentIDs)-1]
				vkCommentIDs = newVKCommentIDs

				s.log.Info("Created additional VK comment batch after repair",
					"telegram_comment_id", comment.TelegramMessageID,
					"vk_comment_id", vkCommentID,
					"batch_index", i)
			}
		}

		firstPartWritten := savedCount == 0 && len(vkCommentIDs) > 0
		skipSaveAttachment := partCreateErr != nil || len(vkCommentIDs) < len(parts)

		// При частичном сбое редактируем только изначально сохранённые ID.
		// Новые комментарии без подтверждённых ID ждут завершения восстановления.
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

			if (len(comment.TelegramAlbumIDs) > 0 || len(reply.Media) > 1) && i < savedCount {
				start := part.AttachmentStart
				if start+len(batch) <= len(original) && slices.Equal(original[start:start+len(batch)], batch) {
					continue
				}
			}

			if err := s.vkClient.VerifyCommentTarget(ctx, post.VKGroupID, post.VKPostID, vkID); err != nil {
				result = errors.Join(result, fmt.Errorf("verify VK comment %d before repair: %w", vkID, err))
				allEditsSucceeded = false
				break
			}

			if err := s.vkClient.EditComment(photoCtx, post.VKGroupID, vkID, part.Text, batch...); err != nil {
				result = errors.Join(result, fmt.Errorf("repair VK comment %d: %w", vkID, err))
				allEditsSucceeded = false
				break
			}

			if err := s.vkClient.VerifyComment(photoCtx, post.VKGroupID, post.VKPostID, vkID, batch...); err != nil {
				result = errors.Join(result, fmt.Errorf("verify repaired VK comment %d: %w", vkID, err))
				allEditsSucceeded = false
				break
			}
			firstPartWritten = firstPartWritten || i == 0
		}

		// При ошибке правки или незавершённом создании частей сохранение вложений пропускается, чтобы не записать неполное состояние.
		if partCreateErr != nil {
			return result
		}

		if !allEditsSucceeded || skipSaveAttachment {
			continue
		}

		saveCtx := context.WithoutCancel(ctx)
		if err := repo.SaveAttachment(saveCtx, comment.ID, strings.Join(attachments, ",")); err != nil {
			result = errors.Join(result, err)
			continue
		}
		if unresolved && firstPartWritten {
			edit := domain.PostLinkEdit{OriginalText: commentTextWithHeader(comment.TelegramHeader, comment.Text),
				ReplyContext: replyContext, SentText: parts[0].Text, Attachments: parts[0].Attachments}
			result = errors.Join(result, s.postRepo.QueueRepairedCommentLinkEdit(saveCtx, post.ID, vkCommentIDs[0], edit))
		}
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

// На вход поступают сообщения по времени Telegram. Родитель обрабатывается раньше ответа.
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

func commentAuthorName(author telegram.CommentAuthor) string {
	if author.Username == "" {
		return author.Name
	}

	name := legacyCommentNumericID.ReplaceAllString(author.Name, "")

	return withoutLegacyCommentDoubleID(name + " (@" + author.Username + ")")
}

func commentPollText(text string, poll *telegram.Poll) string {
	var body strings.Builder
	if text != "" {
		body.WriteString(text)
		body.WriteString("\n\n")
	}

	if poll.Quiz {
		body.WriteString("Викторина. Ниже вопрос и варианты ответа.\n")
	}

	fmt.Fprintf(&body, "Опрос: %s", poll.Question)

	for i, option := range poll.Options {
		fmt.Fprintf(&body, "\n%d. %s", i+1, option)
	}

	return body.String()
}

func (s *MigrationService) migratePost(ctx context.Context, post *domain.Post) error {
	if err := s.postRepo.StartMigration(ctx, post, s.newPostCommentMode()); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}

	fail := func(err error) error {
		// При остановке процесса статус нужно записать даже после отмены основного контекста.
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if errors.Is(err, repository.ErrVKUploadPending) {
			return errors.Join(err, s.postRepo.MarkUploadBlocked(saveCtx, post.ID, err.Error()))
		}

		if dbErr := s.postRepo.MarkFailed(saveCtx, post.ID, err.Error(), s.retryAfter(post.RetryCount+1)); dbErr != nil {
			s.log.Error("Failed to mark post failed", "post_id", post.ID, "error", dbErr)
		}

		s.log.Error("Failed to migrate post",
			"post_id", post.ID,
			"telegram_message_id", post.TelegramMessageID,
			"post_failure_count", post.RetryCount+1,
			"cooldown_threshold", s.cfg.RetryMaxAttempts,
			"error", err)

		return err
	}

	if post.VKPostID == 0 {
		id, edit, err := s.publishPost(ctx, post)
		if errors.Is(err, errEmptyRenderedPost) {
			if err := s.postRepo.MarkSkipped(ctx, post.ID); err != nil {
				return fail(fmt.Errorf("skip empty post: %w", err))
			}

			return nil
		}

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

	if post.VKPollAttachment != "" || post.Poll != nil {
		if err := s.vkClient.VerifyWallPoll(ctx, post.VKGroupID, post.VKPostID, post.VKPollAttachment); err != nil {
			return fail(err)
		}
	}

	if post.CommentMode != domain.CommentModeNone {
		ids, err := s.commentMessageIDs(ctx, post)
		if err != nil {
			return fail(err)
		}

		threads, err := s.tgClient.GetCommentThreads(telegram.WithCommentThreadSource(ctx, false), post.TelegramChannelID, ids)
		if err != nil {
			return fail(fmt.Errorf("read discussion for post %d: %w", post.TelegramMessageID, err))
		}

		if thread := firstCommentThread(ids, threads); thread.MessageID != 0 {
			if err := s.storeComments(ctx, post, ids, thread.MessageID); err != nil {
				return fail(err)
			}
		}

		if err := s.migrateComments(ctx, post, post.VKPostID, true, false); err != nil {
			return fail(fmt.Errorf("post comments are incomplete: %w", err))
		}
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

var errEmptyRenderedPost = errors.New("nothing to publish after rendering Telegram links")

func (s *MigrationService) publishPost(ctx context.Context, post *domain.Post) (int64, *domain.PostLinkEdit, error) {
	if post.Text == "" && post.MediaCount == 0 && post.Poll == nil {
		return 0, nil, errors.New("unsupported Telegram post content")
	}

	expected := post.MediaCount
	if post.Poll != nil {
		expected++
	}

	if expected > vkMaxAttachments {
		return 0, nil, fmt.Errorf("post has %d attachments; VK allows %d", expected, vkMaxAttachments)
	}

	attachments, audioOnly, err := s.processMedia(ctx, post)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to process media: %w", err)
	}

	if post.Poll != nil {
		pollAttachment, err := s.preparePoll(ctx, s.postRepo, post)
		if err != nil {
			return 0, nil, fmt.Errorf("failed to create poll: %w", err)
		}

		post.VKPollAttachment = pollAttachment
		poll := post.Poll
		if err := s.vkClient.CheckPoll(ctx, post.VKGroupID, pollAttachment, poll.Question, poll.Options, poll.AllowMultiple, poll.Anonymous, poll.RevotingDisabled, poll.EndDate); err != nil {
			return 0, nil, err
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
	sourceText := post.Text
	if audioOnly && post.Poll == nil && len(post.ReplyTargets) == 0 {
		sourceText = ""
	}

	if post.Poll != nil && strings.TrimSpace(sourceText) == "" {
		sourceText = "Опрос"
	}
	replyContext := s.postReplyContext(post)

	text, unresolved, err := s.rewritePublicationText(ctx, mapping, sourceText, replyContext, post.ReplyTargets...)
	if err != nil {
		return 0, nil, err
	}

	explicitPreview := len(attachments) == 0 && validWallPreviewURL(post.PreviewURL) &&
		(!isPrivateTelegramURL(post.PreviewURL) || strings.Contains(text, post.PreviewURL))
	if explicitPreview {
		attachments = []string{post.PreviewURL}
	}

	if len(attachments) == 0 && strings.TrimSpace(text) == "" && strings.TrimSpace(sourceText) != "" && !unresolved {
		return 0, nil, errEmptyRenderedPost
	}

	vkPostID, rejected, err := s.submitWallPost(ctx, post, text, attachments)
	if explicitPreview && rejected && ctx.Err() == nil &&
		(vk.WallPostAttachmentRejected(err) || errors.Is(err, api.ErrWallLinksForbidden)) {
		// Первая попытка получила явный отказ, и её резервирование снято.
		// Оставляем URL в тексте и повторяем с тем же идентификатором публикации.
		attachments = nil
		vkPostID, rejected, err = s.submitWallPost(ctx, post, text, attachments)
	}

	var gifErr *vk.GIFRejection
	confirmedGIF := false
	contextual := len(attachments) == 1 && vk.WallPostAttachmentRejected(err)
	if rejected && ctx.Err() == nil && errors.Is(err, api.ErrParam) && !errors.As(err, &gifErr) {
		refreshed, confirmed, refreshErr := s.refreshSavedGIFKeys(ctx, post, attachments, contextual)
		confirmedGIF = confirmed

		if refreshErr != nil {
			return 0, nil, errors.Join(err, refreshErr)
		}

		if refreshed {
			vkPostID, rejected, err = s.submitWallPost(ctx, post, text, attachments)
		}
	}

	if rejected && ctx.Err() == nil {
		if !errors.As(err, &gifErr) && contextual && confirmedGIF && vk.WallPostAttachmentRejected(err) {
			gifErr = &vk.GIFRejection{Stage: "wall.post attachments for verified single GIF", Code: api.ErrParam}
		}
	}

	if rejected && ctx.Err() == nil && gifErr != nil {
		replaced, replaceErr := s.replaceRejectedWallGIF(ctx, post, attachments, gifErr)
		if replaceErr != nil {
			return 0, nil, errors.Join(err, replaceErr)
		}

		if replaced {
			vkPostID, _, err = s.submitWallPost(ctx, post, text, attachments)
		}
	}

	if err != nil {
		return 0, nil, err
	}

	var edit *domain.PostLinkEdit
	if unresolved {
		edit = &domain.PostLinkEdit{OriginalText: sourceText, ReplyContext: replyContext, ReplyTargets: post.ReplyTargets, SentText: text, Attachments: attachments, Carousel: post.Carousel}
	}

	return vkPostID, edit, nil
}

// submitWallPost разрешает менять вложения после явного отказа и успешного снятия исходного резервирования.
func (s *MigrationService) submitWallPost(ctx context.Context, post *domain.Post, text string, attachments []string) (int64, bool, error) {
	// Все квитанции уже сохранены. Сбой чтения откладывает публикацию и не инициирует повторную загрузку.
	videoCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	var orderedMedia []*domain.Media
	if slices.ContainsFunc(attachments, func(ref string) bool { return strings.HasPrefix(ref, "video") }) {
		media, err := s.mediaRepo.GetByPostID(videoCtx, post.ID)
		if err != nil {
			return 0, false, fmt.Errorf("read saved video confirmations: %w", err)
		}

		for _, item := range media {
			if !item.Excluded {
				orderedMedia = append(orderedMedia, item)
			}
		}
	}

	for i, attachment := range attachments {
		if !strings.HasPrefix(attachment, "video") {
			continue
		}

		confirmed := i < len(orderedMedia) && orderedMedia[i].VKPlaybackConfirmed &&
			orderedMedia[i].Status == domain.StatusCompleted && !orderedMedia[i].VKUploadPending &&
			orderedMedia[i].VKVideoReservation == "" && orderedMedia[i].VKAttachmentType == domain.MediaTypeVideo &&
			"video"+orderedMedia[i].VKAttachmentID == attachment
		ready, err := s.vkClient.CheckWallVideo(videoCtx, attachment, !confirmed)
		if confirmed && errors.Is(err, vk.ErrWallVideoUnverified) {
			// Ручная сверка восполняет отсутствие сигнала воспроизведения у того же вложения.
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("verify wall video at position %d: %w", i+1, err)
		}

		if ready != attachment {
			attachments = slices.Clone(attachments)
			attachments[i] = ready
		}
	}

	var guid string
	if err := reserveVKOperation(ctx,
		func(ctx context.Context) error {
			var err error
			guid, err = s.postRepo.BeginPostPublication(ctx, post.ID)

			return err
		},
		func(ctx context.Context) error { return s.postRepo.CancelPostPublication(ctx, post.ID) }); err != nil {
		return 0, false, err
	}

	vkPostID, err := s.vkClient.CreatePost(ctx, post.VKGroupID, text, attachments, guid, post.Carousel)
	if err == nil {
		return vkPostID, false, nil
	}

	rejected := vk.PublicationRejected(err)
	if rejected {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		cancelErr := s.postRepo.CancelPostPublication(saveCtx, post.ID)
		rejected = cancelErr == nil
		err = errors.Join(err, cancelErr)
	}

	return 0, rejected, fmt.Errorf("failed to create VK post: %w", err)
}

func (s *MigrationService) retryOperation(ctx context.Context, operation func() error) error {
	return s.newRetryOperation(ctx, nil)(operation)
}

// newRetryOperation задаёт общий лимит попыток для подготовки медиа и загрузки.
// Повтор загрузки может использовать исходные данные в памяти.
func (s *MigrationService) newRetryOperation(ctx context.Context, stop func(error) bool) func(func() error) error {
	maxAttempts := max(1, s.cfg.RetryMaxAttempts)
	delay := time.Duration(s.cfg.RetryInitialDelay) * time.Second
	attempt := 1

	return func(operation func() error) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}

			err := operation()
			if err == nil || errors.Is(err, errMediaUploadIDNotSaved) || errors.Is(err, repository.ErrVKUploadPending) || errors.Is(err, vk.ErrCaptchaRequired) {
				return err
			}

			if ctx.Err() != nil {
				return ctx.Err()
			}

			if attempt > maxAttempts || stop != nil && stop(err) {
				return err
			}

			if attempt == maxAttempts {
				attempt++

				return fmt.Errorf("max retry attempts reached: %w", err)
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
			attempt++
			delay = min(2*delay, 30*time.Second)
		}
	}
}

// processMedia загружает все медиа поста в VK. Уже загруженные медиа переиспользуются.
// Если хотя бы одно медиа не загрузилось — возвращается ошибка, чтобы пост не ушёл без вложений.
func (s *MigrationService) processMedia(ctx context.Context, post *domain.Post) ([]string, bool, error) {
	retry := s.newRetryOperation(ctx, permanentMediaError)
	var attachments []string
	var audioOnly bool

	err := retry(func() error {
		var err error
		attachments, audioOnly, err = s.processMediaOnce(ctx, post, retry)

		return err
	})

	return attachments, audioOnly, err
}

func (s *MigrationService) processMediaOnce(ctx context.Context, post *domain.Post, retry func(func() error) error) ([]string, bool, error) {
	mediaList, err := s.mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get media: %w", err)
	}

	if post.MediaCount > len(mediaList) {
		return nil, false, fmt.Errorf("post has %d of %d Telegram attachments in the database", len(mediaList), post.MediaCount)
	}

	var attachments []string
	audioOnly := len(mediaList) > 0

	for _, media := range mediaList {
		if media.Status == domain.StatusUploadTooLarge {
			return nil, false, fmt.Errorf("media %d: %w", media.ID, vk.ErrDocumentTooLarge)
		}
	}

	// Собираем список до создания пакетного загрузчика Telegram.
	deletedVideos := make(map[int64]bool)
	for _, media := range mediaList {
		// Подтверждённое вложение проверяется перед публикацией, где отказ VK останавливает перенос без новой загрузки.
		if media.VKPlaybackConfirmed || media.VKUploadPending || media.Excluded || media.Status != domain.StatusCompleted ||
			media.VKAttachmentType != domain.MediaTypeVideo || media.VKAttachmentID == "" {
			continue
		}

		_, err := s.vkClient.CheckWallVideo(ctx, "video"+media.VKAttachmentID, false)
		deletedVideos[media.ID] = errors.Is(err, vk.ErrWallVideoDeleted)
	}

	var download func(context.Context, int, int, int64) (*telegram.DownloadedFile, error)
	for i, media := range mediaList {
		audioOnly = audioOnly && media.TelegramFileType == domain.MediaTypeAudio
		if media.VKUploadPending {
			return nil, false, fmt.Errorf("media %d has an %w", media.ID, repository.ErrVKUploadPending)
		}

		if media.Excluded {
			s.log.Info("Manually excluded album photo", "post_id", post.ID, "media_id", media.ID,
				"telegram_message_id", media.TelegramMessageID, "position", i+1, "reason", media.ExclusionReason)

			continue
		}

		if media.Status == domain.StatusCompleted && media.VKAttachmentID != "" && !deletedVideos[media.ID] {
			attachments = append(attachments, media.VKAttachmentType+media.VKAttachmentID)
			continue
		}

		if download == nil {
			messageIDs := []int{media.TelegramMessageID}
			for _, item := range mediaList[i+1:] {
				if item.VKUploadPending {
					break
				}
				if !item.Excluded && (item.Status != domain.StatusCompleted || item.VKAttachmentID == "" || deletedVideos[item.ID]) {
					messageIDs = append(messageIDs, item.TelegramMessageID)
				}
			}
			download = s.tgClient.PostMediaDownloader(post.TelegramChannelID, messageIDs)
		}

		file, err := s.downloadPostMedia(ctx, media, download)
		if err != nil {
			return nil, false, err
		}

		audioOnly = audioOnly && file.Type == domain.MediaTypeAudio
		file, err = prepareUploadPhoto(ctx, file)
		if err != nil {
			return nil, false, fmt.Errorf("prepare media %d: %w", media.ID, err)
		}

		var attachment string
		if err := retry(func() error {
			if isTelegramAnimation(file.Type) {
				var err error
				attachment, err = s.uploadWallAnimation(ctx, post, media, file)

				return err
			}

			kind, id, err := s.savePostMedia(ctx, post, media, file)
			if err == nil {
				attachment = kind + id
				s.log.Info("Media uploaded", "media_id", media.ID, "vk_attachment_type", kind)
			}

			return err
		}); err != nil {
			if errors.Is(err, vk.ErrDocumentTooLarge) && !errors.Is(err, repository.ErrVKUploadPending) {
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				err = errors.Join(err, s.mediaRepo.UpdateStatus(saveCtx, media.ID, domain.StatusUploadTooLarge, err.Error()))
				cancel()
			}

			return nil, false, fmt.Errorf("upload media %d (%s) to VK: %w", media.ID, media.TelegramFileType, err)
		}
		attachments = append(attachments, attachment)
	}

	return attachments, audioOnly, nil
}

func (s *MigrationService) uploadMediaWithStart(ctx context.Context, groupID int64, file *telegram.DownloadedFile, start func() error, uploadPhoto func(context.Context, int64, []byte, string) (string, string, error)) (string, string, error) {
	send := func(upload func(context.Context, int64, []byte, string) (string, string, error), data []byte, name string) (string, string, error) {
		if err := start(); err != nil {
			return "", "", err
		}

		return upload(ctx, groupID, data, name)
	}

	// Подготовка уже выбрала тип вложения, включая документы сверх лимита пикселей.
	kind := file.Type

	// Telegram может отправить MP4 как файл, указав только имя.
	// Явная классификация аудио, анимации и стикеров имеет приоритет.
	if kind == domain.MediaTypeDocument && file.MimeType == "video/mp4" && http.DetectContentType(file.Data) == "video/mp4" {
		kind = domain.MediaTypeVideo
	}

	switch kind {
	case domain.MediaTypePhoto:
		return send(uploadPhoto, file.Data, file.FileName)
	case domain.MediaTypeVideo:
		prepared, err := prepareUploadVideo(ctx, file)
		if err != nil {
			return "", "", err
		}
		if s.cfg != nil && s.cfg.MaxFileSizeBytes() > 0 && int64(len(prepared.Data)) > s.cfg.MaxFileSizeBytes() {
			return "", "", fmt.Errorf("%w: normalized file exceeds MAX_FILE_SIZE_MB", errInvalidUploadVideo)
		}

		return send(s.vkClient.UploadVideo, prepared.Data, prepared.FileName)
	case domain.MediaTypeTGS:
		gif, err := tgsAsGIF(ctx, file.Data)
		if err != nil {
			return "", "", err
		}

		return send(s.vkClient.UploadDocument, gif, mediaFileName(file.FileName, ".gif"))
	case domain.MediaTypeAnimation:
		gif := file.Data
		if http.DetectContentType(gif) != "image/gif" {
			var err error
			gif, err = animationAsGIF(ctx, file.Data, file.MimeType == "video/webm")
			if err != nil {
				return "", "", fmt.Errorf("convert Telegram animation to GIF: %w", err)
			}
		}

		return send(s.vkClient.UploadDocument, gif, mediaFileName(file.FileName, ".gif"))
	case domain.MediaTypeDocument:
		return send(s.vkClient.UploadDocument, file.Data, file.FileName)
	case domain.MediaTypeAudio:
		data, err := audioAsVideo(ctx, file)
		if err != nil {
			return "", "", fmt.Errorf("convert audio to MP4: %w", err)
		}

		return send(s.vkClient.UploadVideo, data, mediaFileName(file.FileName, ".mp4"))
	default:
		return "", "", fmt.Errorf("unsupported media type: %s", file.Type)
	}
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
	if post.CommentMode == domain.CommentModeNone {
		return nil
	}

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

	legacyThreads := make(map[int]map[int]telegram.Comment)
	verifiedParents := make(map[int64]time.Time)

	for _, comment := range comments {
		if !commentPublicationAllowed(post, comment) {
			continue
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		if comment.VKPublicationPending {
			return fmt.Errorf("comment %d has an unresolved VK publication", comment.TelegramMessageID)
		}

		if comment.Status == domain.StatusCompleted {
			continue
		}

		if comment.Status == domain.StatusUploadTooLarge {
			return fmt.Errorf("Telegram comment %d: %w", comment.TelegramMessageID, vk.ErrDocumentTooLarge)
		}

		if respectCooldown && comment.RetryAfter != nil && time.Now().Before(*comment.RetryAfter) {
			return fmt.Errorf("Telegram comment %d retry scheduled for %s: %s",
				comment.TelegramMessageID, comment.RetryAfter.Format(time.RFC3339), comment.ErrorMessage)
		}

		guid := commentPublicationGUID(post.VKGroupID, vkPostID, comment)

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

		vkCommentIDs := slices.Clone(comment.VKCommentIDs)
		if len(vkCommentIDs) == 0 && comment.VKCommentID > 0 {
			vkCommentIDs = []int64{comment.VKCommentID}
		}

		sourceText := comment.Text
		audioOnly := comment.TelegramAudioOnly
		if sourceText != "" && audioOnly == nil && len(vkCommentIDs) == 0 &&
			comment.TelegramMediaThreadID != 0 && post.TelegramChannelID != 0 {
			audioOnly, err = s.legacyCommentAudioOnly(ctx, post.TelegramChannelID, comment, legacyThreads)
			if err != nil {
				return fmt.Errorf("read source media of Telegram comment %d: %w", comment.TelegramMessageID, err)
			}

			if audioOnly != nil {
				if err := repo.SaveAudioOnly(ctx, comment.ID, *audioOnly); err != nil {
					return fmt.Errorf("save source media classification for Telegram comment %d: %w", comment.TelegramMessageID, err)
				}
			}
		}

		if audioOnly != nil && *audioOnly {
			sourceText = ""
		}

		replyContext := commentReplyContext(comment.ReplyContext)
		mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}
		var firstVKID int64
		if len(vkCommentIDs) > 0 {
			firstVKID = vkCommentIDs[0]
		}

		text, unresolved, err := s.renderSavedCommentText(ctx, mapping, vkPostID, firstVKID, sourceText, replyContext)
		if err != nil {
			return err
		}

		firstUpload := comment.VKAttachment == ""
		attachments, err := s.commentAttachments(ctx, repo, post, comment)
		if err != nil {
			failure := fmt.Errorf("prepare comment %d: %w", comment.ID, err)

			if errors.Is(err, repository.ErrVKUploadPending) {
				return failure
			}

			if errors.Is(err, vk.ErrDocumentTooLarge) {
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()

				return errors.Join(failure, repo.MarkUploadTooLarge(saveCtx, comment.ID, failure.Error()))
			}

			return errors.Join(failure,
				repo.MarkFailed(ctx, comment.ID, err.Error(), s.retryAfter(comment.RetryCount+1)))
		}

		if len(attachments) == 0 && len(vkCommentIDs) == 0 {
			exclusion, err := commentPhotoExclusion(ctx, repo, comment.ID)
			if err != nil {
				return err
			}

			empty := strings.TrimSpace(commentTextWithHeader(comment.TelegramHeader, text)) == ""
			if exclusion.Slot != "" && !exclusion.Restored {
				empty = strings.TrimSpace(sourceText) == ""
			}

			empty = empty || (strings.TrimSpace(text) == "" && strings.TrimSpace(sourceText) != "" && !unresolved)

			if empty {
				if err := repo.MarkCompleted(ctx, comment.ID, 0, nil, nil); err != nil {
					return err
				}
				continue
			}
		}

		header := comment.TelegramHeader
		if len(vkCommentIDs) == 0 {
			header = withoutCommentHeaderMentions(withoutLegacyTelegramHeader(header))
		}

		parts, err := plannedCommentParts(ctx, repo, comment.ID, header, text, attachments, replyToVKID, guid)
		if err != nil {
			return err
		}
		if len(vkCommentIDs) > len(parts) {
			return fmt.Errorf("VK comment ID count (%d) exceeds parts count (%d) for comment %d", len(vkCommentIDs), len(parts), comment.TelegramMessageID)
		}

		if len(vkCommentIDs) < len(parts) {
			if err := checkCommentChronology(ctx, repo, post.ID, comment); err != nil {
				return err
			}
		}

		photoCtx, err := commentPhotoContext(ctx, repo, comment.ID, attachments)
		if err != nil {
			return err
		}

		if len(vkCommentIDs) > 0 && comment.TelegramMediaThreadID != 0 {
			photoCtx = vk.WithSavedCommentPhotoSource(photoCtx, func(ctx context.Context, attachment string) ([]byte, error) {
				return s.savedCommentPhoto(ctx, repo, post, comment, attachment)
			})
		}

		if verifiedAt, ok := verifiedParents[replyToVKID]; ok {
			photoCtx = vk.WithVerifiedReplyParent(photoCtx, replyToVKID, verifiedAt)
		}

		if post.CommentMode == domain.CommentModeDiscussion {
			for i := 1; i < len(parts); i++ {
				parts[i].ReplyToID = 0
			}
		}

		var lastPartVerifiedAt time.Time
		for i, part := range parts {
			if i < len(vkCommentIDs) {
				id := vkCommentIDs[i]

				err := s.vkClient.VerifyComment(photoCtx, post.VKGroupID, vkPostID, id, part.Attachments...)
				if err == nil {
					continue
				}

				if !errors.Is(err, vk.ErrCommentAttachmentsMissing) {
					return fmt.Errorf("verify saved VK comment %d: %w", id, err)
				}
			}

			var prepared []string
			if len(parts) == 1 && firstUpload {
				prepared, err = s.vkClient.PrepareCommentVideos(ctx, part.Attachments)
			} else {
				prepared, err = s.vkClient.CheckCommentVideos(ctx, part.Attachments, nil)
				// После перезапуска время ожидания неизвестно. Для нового комментария ждём полный интервал.
				if i >= len(vkCommentIDs) && errors.Is(err, vk.ErrCommentShortVideosProcessing) && len(prepared) == len(part.Attachments) {
					prepared, err = s.vkClient.PrepareCommentVideos(ctx, prepared)
				}
			}

			// Сохраняем восстановленные ключи, даже если другое вложение этой части ещё обрабатывается.
			if len(prepared) == len(part.Attachments) && !slices.Equal(part.Attachments, prepared) {
				copy(part.Attachments, prepared)
				value := strings.Join(attachments, ",")

				if err := repo.SaveAttachment(ctx, comment.ID, value); err != nil {
					return fmt.Errorf("save resolved video attachments for comment %d: %w", comment.ID, err)
				}
				comment.VKAttachment = value
			}

			attemptShortVideos := i >= len(vkCommentIDs) && errors.Is(err, vk.ErrCommentShortVideosWaitExpired) &&
				len(prepared) == len(part.Attachments)
			if errors.Is(err, vk.ErrCommentVideosProcessing) && !attemptShortVideos || err == nil && len(prepared) != len(part.Attachments) {
				return fmt.Errorf("Telegram comment %d is waiting for videos in part %d of %d: %w",
					comment.TelegramMessageID, i+1, len(parts), vk.ErrCommentVideosProcessing)
			}

			if err != nil && !attemptShortVideos {
				return fmt.Errorf("check videos for Telegram comment %d part %d: %w", comment.TelegramMessageID, i+1, err)
			}

			if i < len(vkCommentIDs) {
				id := vkCommentIDs[i]
				if err := s.vkClient.RestoreCommentAttachments(photoCtx, post.VKGroupID, vkPostID, id, part.Text, part.Text, part.Attachments...); err != nil {
					return fmt.Errorf("restore native attachments in VK comment %d: %w", id, err)
				}

				continue
			}

			publishCtx := vk.WithDeletedReplyFallback(photoCtx, replyToVKID)
			if attemptShortVideos {
				publishCtx = vk.WithSingleCommentPublicationAttempt(publishCtx)
			}

			vkCommentIDs, err = s.createCommentPart(publishCtx, repo, post.VKGroupID, vkPostID, comment, part, vkCommentIDs)
			if err != nil {
				if attemptShortVideos && vk.PublicationRejected(err) && len(vkCommentIDs) == i {
					saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()

					retryAt := time.Now().Add(5 * time.Minute)

					return errors.Join(err, repo.MarkFailed(saveCtx, comment.ID, err.Error(), &retryAt))
				}

				return err
			}

			if i == len(parts)-1 {
				lastPartVerifiedAt = time.Now()
			}
		}

		var edit *domain.PostLinkEdit
		if unresolved {
			edit = &domain.PostLinkEdit{OriginalText: commentTextWithHeader(header, sourceText), ReplyContext: replyContext, SentText: parts[0].Text, Attachments: parts[0].Attachments}
		}

		if err := repo.MarkCompleted(context.WithoutCancel(ctx), comment.ID, vkCommentIDs[0], edit, vkCommentIDs); err != nil {
			return fmt.Errorf("save published VK comment %d: %w", vkCommentIDs[0], err)
		}

		if !lastPartVerifiedAt.IsZero() {
			verifiedParents[vkCommentIDs[len(vkCommentIDs)-1]] = lastPartVerifiedAt
		}

		s.log.Info("Comment migrated",
			"comment_id", comment.ID,
			"vk_comment_ids", vkCommentIDs)
	}

	return nil
}

func commentPublicationGUID(groupID, postID int64, comment *domain.Comment) string {
	key := fmt.Sprintf("comment:%d:%d:%d", groupID, postID, comment.ID)
	if comment.VKPublicationGUID != "" {
		key += ":" + comment.VKPublicationGUID
	}
	sum := sha256.Sum256([]byte(key))

	return fmt.Sprintf("%x", sum[:12])
}

func (s *MigrationService) createCommentPart(ctx context.Context, repo commentRepository, groupID, postID int64, comment *domain.Comment, part CommentAttachmentPartInfo, ids []int64) ([]int64, error) {
	if err := reserveVKOperation(ctx,
		func(ctx context.Context) error { return repo.BeginCommentPublication(ctx, comment.ID) },
		func(ctx context.Context) error { return repo.CancelCommentPublication(ctx, comment.ID) }); err != nil {
		return ids, err
	}

	text := part.Text
	if part.PartIndex > 0 {
		// В продолжении есть только подпись. Уже опубликованные части исправит исторический проход.
		text = withoutCommentHeaderMentions(text)
	}

	id, err := s.vkClient.CreateComment(ctx, groupID, postID, part.ReplyToID, text, part.GUID, part.Attachments...)
	fields := []any{"post_id", postID, "telegram_message_id", comment.TelegramMessageID,
		"comment_id", comment.ID, "part_index", part.PartIndex, "reply_to_comment", part.ReplyToID,
		"guid", part.GUID, "vk_comment_id", id}
	if err != nil {
		var code api.ErrorType
		if errors.As(err, &code) {
			fields = append(fields, "vk_error_code", int(code))
		}

		if vk.PublicationRejected(err) {
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()

			err = errors.Join(err, repo.CancelCommentPublication(saveCtx, comment.ID))
		}
		s.log.Warn("VK rejected or did not confirm comment publication", append(fields, "error", err)...)

		return ids, fmt.Errorf("create VK comment %d part %d: %w", comment.ID, part.PartIndex, err)
	}

	if id <= 0 || slices.Contains(ids, id) {
		s.log.Warn("VK returned an invalid or repeated comment ID", fields...)

		return ids, fmt.Errorf("VK returned invalid or repeated ID %d for comment %d part %d", id, comment.ID, part.PartIndex)
	}

	// Сохраняем квитанцию записи до любых проверочных чтений.
	// Следующий цикл проверит именно этот ID перед переносом следующей части или ответов.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	updated := append(slices.Clone(ids), id)
	saveErr := s.retryOperation(saveCtx, func() error { return repo.SaveVKCommentIDs(saveCtx, comment.ID, updated) })
	cancel()

	if saveErr != nil {
		return ids, fmt.Errorf("VK comment %d acknowledged but local ID could not be saved: %w", id, saveErr)
	}

	verifyCtx, finishVerification := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer finishVerification()

	var terminal error
	err = s.retryOperation(verifyCtx, func() error {
		err := s.vkClient.VerifyComment(verifyCtx, groupID, postID, id, part.Attachments...)
		if errors.Is(err, vk.ErrCommentPublicationConflict) || errors.Is(err, vk.ErrCommentPhotoUnverified) {
			terminal = err

			return nil
		}

		return err
	})

	if err = errors.Join(err, terminal); err != nil {
		s.log.Warn("VK comment publication could not be verified", append(fields, "error", err)...)

		return updated, fmt.Errorf("verify VK comment %d for post %d: %w", id, postID, err)
	}

	s.log.Info("VK comment publication verified", fields...)

	return updated, nil
}

// checkCommentChronology проверяет порядок добавления комментариев под блокировкой поста.
func checkCommentChronology(ctx context.Context, repo commentRepository, postID int64, comment *domain.Comment) error {
	allComments, err := repo.GetAllByPostID(ctx, postID)
	if err != nil {
		return fmt.Errorf("get comments for post %d during chronology guard: %w", postID, err)
	}

	for i, current := range allComments {
		if current.VKPublicationPending {
			return fmt.Errorf("chronology guard: comment %d has an unresolved VK publication", current.TelegramMessageID)
		}

		if current.ID != comment.ID {
			continue
		}

		for _, later := range allComments[i+1:] {
			if later.VKPublicationPending || later.Status == domain.StatusCompleted || later.VKCommentID > 0 || len(later.VKCommentIDs) > 0 {
				return fmt.Errorf("chronology guard: cannot append comment %d after published comment %d", comment.TelegramMessageID, later.TelegramMessageID)
			}
		}

		return nil
	}

	return fmt.Errorf("current comment %d not found in post comments during chronology guard", comment.TelegramMessageID)
}

func (s *MigrationService) commentAttachments(ctx context.Context, repo commentRepository, post *domain.Post, comment *domain.Comment) ([]string, error) {
	retry := s.newRetryOperation(ctx, permanentMediaError)
	var attachments []string

	err := retry(func() error {
		var err error
		attachments, err = s.commentAttachmentsOnce(ctx, repo, post, comment, retry)

		return err
	})

	return attachments, err
}

func (s *MigrationService) commentAttachmentsOnce(ctx context.Context, repo commentRepository, post *domain.Post, comment *domain.Comment, retry func(func() error) error) ([]string, error) {
	if comment.TelegramMediaThreadID == 0 {
		return nil, nil
	}

	if comment.VKAttachment != "" {
		attachments := strings.Split(comment.VKAttachment, ",")
		for i, att := range attachments {
			attachments[i] = commentAttachmentFormat(att)
		}

		return attachments, nil
	}

	if post.CommentMode == domain.CommentModeDiscussion {
		ctx = telegram.WithCommentSenderChannel(ctx, comment.TelegramSenderChannelID)
	}

	if err := repo.CheckCommentMediaUploads(ctx, comment.ID); err != nil {
		return nil, err
	}

	exclusion, err := commentPhotoExclusion(ctx, repo, comment.ID)
	if err != nil {
		return nil, err
	}

	skipping := exclusion.Slot != "" && !exclusion.Restored
	if exclusion.Slot != "" {
		var message, index int
		_, _ = fmt.Sscanf(exclusion.Slot, "%d:%d", &message, &index)
		ctx = telegram.WithCommentPhotoPin(ctx, message, index, exclusion.PhotoID)
	}

	ids := comment.TelegramAlbumIDs
	if len(ids) == 0 {
		ids = []int{comment.TelegramMessageID}
	}

	var attachments []string
	position := -1
	for _, id := range ids {
		mediaIndex := 0

		limit := vkMaxAttachments - len(attachments)
		if position >= 0 {
			limit--
		}

		err := s.tgClient.VisitCommentAttachments(ctx, post.TelegramChannelID, comment.TelegramMediaThreadID,
			id, limit, s.cfg.MaxFileSizeBytes(), func(download func() (*telegram.DownloadedFile, error)) error {
				slot := fmt.Sprintf("%d:%d", id, mediaIndex)
				mediaIndex++
				if skipping && slot == exclusion.Slot {
					position = len(attachments)

					return nil
				}

				attachment, err := repo.CommentMediaUpload(ctx, comment.ID, slot)
				if err != nil {
					return err
				}

				if attachment != "" {
					attachments = append(attachments, attachment)

					return nil
				}

				file, err := download()
				if err != nil {
					return err
				}

				prepare := sync.OnceValues(func() (*telegram.DownloadedFile, error) {
					return prepareUploadPhoto(ctx, file)
				})

				if err := retry(func() error {
					var err error
					attachment, err = s.commentMediaAttachment(ctx, repo, post.VKGroupID, comment.ID, slot, prepare)

					return err
				}); err != nil {
					return fmt.Errorf("upload comment media (%s): %w", file.Type, err)
				}
				attachments = append(attachments, attachment)

				return nil
			})
		if err != nil {
			return nil, fmt.Errorf("download attachment for comment member %d: %w", id, err)
		}
	}

	if skipping {
		if position < 0 || len(attachments) >= vkMaxAttachments {
			return nil, errors.New("excluded photo slot or original attachment count changed")
		}

		if err := repo.(*repository.CommentRepository).SaveExcludedPhotoParts(ctx, comment.ID, position, exclusionPartWidths(len(attachments), position)); err != nil {
			return nil, err
		}

		s.log.Info("Manually excluded comment photo", "comment_id", comment.ID, "slot", exclusion.Slot,
			"position", position+1, "reason", exclusion.Reason)
	}

	value := strings.Join(attachments, ",")
	if err := repo.SaveAttachment(ctx, comment.ID, value); err != nil {
		return nil, fmt.Errorf("save comment attachments: %w", err)
	}
	comment.VKAttachment = value

	return attachments, nil
}
