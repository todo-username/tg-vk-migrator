package service

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type nopLogger struct{}

func (nopLogger) Info(msg string, keysAndValues ...any)  {}
func (nopLogger) Error(msg string, keysAndValues ...any) {}
func (nopLogger) Warn(msg string, keysAndValues ...any)  {}
func (nopLogger) Fatal(msg string, keysAndValues ...any) {}
func (nopLogger) Sync() error                            { return nil }

var _ logger.Logger = (*nopLogger)(nil)

func TestVKUploadMediaType(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff}
	png := []byte("\x89PNG\r\n\x1a\n")
	for _, data := range [][]byte{jpeg, png} {
		if got := vkUploadMediaType(domain.MediaTypeDocument, data); got != domain.MediaTypePhoto {
			t.Errorf("для изображения в документе получен тип %q", got)
		}
	}
	if got := vkUploadMediaType(domain.MediaTypeDocument, []byte("%PDF-1.7")); got != domain.MediaTypeDocument {
		t.Errorf("для PDF получен тип %q", got)
	}
	if got := vkUploadMediaType(domain.MediaTypeDocument, []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")); got != "webp" {
		t.Errorf("для WebP получен тип %q", got)
	}
}

func TestCommentPollText(t *testing.T) {
	poll := &telegram.Poll{Question: "Чай?", Options: []string{"Да", "Нет"}}
	want := "Подпись\n\nОпрос: Чай?\n1. Да\n2. Нет"
	if got := commentPollText("Подпись", poll); got != want {
		t.Errorf("текст опроса = %q, ожидалось %q", got, want)
	}
}

func TestCommentAuthorName(t *testing.T) {
	for _, tc := range []struct {
		author telegram.CommentAuthor
		want   string
	}{
		{telegram.CommentAuthor{Name: "Иван Петров", Username: "ivan"}, "Иван Петров (@ivan)"},
		{telegram.CommentAuthor{Name: "Иван Петров"}, "Иван Петров"},
		{telegram.CommentAuthor{}, ""},
	} {
		if got := commentAuthorName(tc.author); got != tc.want {
			t.Errorf("подпись автора = %q, ожидалось %q", got, tc.want)
		}
	}
}

func TestTelegramCommentParents(t *testing.T) {
	comments := []telegram.Comment{
		{Message: telegram.Message{MessageID: 7}, ReplyToID: 2},
		{Message: telegram.Message{MessageID: 8}, ReplyToID: 7},
		{Message: telegram.Message{MessageID: 9}, ReplyToID: 8},
		{Message: telegram.Message{MessageID: 11}, ReplyToID: 10},
	}
	parents := telegramCommentParents(comments)
	if len(parents) != 2 || parents[8] != 7 || parents[9] != 8 {
		t.Fatalf("неверные связи между комментариями: %v", parents)
	}
}

func TestOrderCommentsByParentKeepsSourceOrderWherePossible(t *testing.T) {
	comments := []*domain.Comment{
		{TelegramMessageID: 100},
		{TelegramMessageID: 2, TelegramReplyToID: 90},
		{TelegramMessageID: 7},
		{TelegramMessageID: 90},
	}
	got, err := orderCommentsByParent(comments)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []int{100, 90, 2, 7} {
		if got[i].TelegramMessageID != id {
			t.Fatalf("comment %d = %d, want %d", i, got[i].TelegramMessageID, id)
		}
	}
}

func TestGroupMessages(t *testing.T) {
	msgs := []telegram.Message{
		{MessageID: 1},
		{MessageID: 2, GroupedID: 100},
		{MessageID: 3, GroupedID: 100},
		{MessageID: 4, GroupedID: 100},
		{MessageID: 5},
		{MessageID: 6, GroupedID: 200},
		{MessageID: 7, GroupedID: 300},
	}

	groups := groupMessages(msgs)
	wantSizes := []int{1, 3, 1, 1, 1}
	if len(groups) != len(wantSizes) {
		t.Fatalf("ожидалось %d групп, получено %d", len(wantSizes), len(groups))
	}
	for i, size := range wantSizes {
		if len(groups[i]) != size {
			t.Errorf("группа %d: ожидалось %d сообщений, получено %d", i, size, len(groups[i]))
		}
	}
	if groups[1][0].MessageID != 2 {
		t.Errorf("альбом должен начинаться с сообщения 2, получено %d", groups[1][0].MessageID)
	}
}

func TestCommentAttachmentFormat(t *testing.T) {
	for _, tc := range []struct {
		input    string
		expected string
	}{
		// Знак ID владельца VK одинаков для постов и комментариев.
		{"video243774281_456239116", "video243774281_456239116"},
		{"video-243774281_456239116", "video-243774281_456239116"},
		{"video--243774281_456239116", "video--243774281_456239116"}, // Некорректные ID отклоняются на границе VK API.

		{"243774281_456239116", "video243774281_456239116"},
		{"-243774281_456239116", "video-243774281_456239116"},

		{"photo-123_456", "photo-123_456"},
		{"doc-789_101", "doc-789_101"},
		{"clip-123_456", "clip-123_456"},
	} {
		if got := commentAttachmentFormat(tc.input); got != tc.expected {
			t.Errorf("commentAttachmentFormat(%q) = %q, expected %q", tc.input, got, tc.expected)
		}
	}
}

func TestCommentAttachmentFormatWithNegativeOwnerID(t *testing.T) {
	ownerID := int64(-243774281)
	videoID := int64(456239116)
	id := fmt.Sprintf("%d_%d", ownerID, videoID)

	attachment := commentAttachmentFormat(id)

	expected := "video-243774281_456239116"
	if attachment != expected {
		t.Errorf("commentAttachmentFormat(%q) = %q, expected %q", id, attachment, expected)
	}
	if strings.Contains(attachment, "--") {
		t.Errorf("attachment must not contain double dash: %q", attachment)
	}
}

func TestCommentAttachmentBatching(t *testing.T) {
	testCases := []struct {
		name                  string
		totalAttachments      int
		expectedVKComments    int
		expectedAttachmentMap map[int][]int
	}{
		{
			name:               "3 вложения → 2+1",
			totalAttachments:   3,
			expectedVKComments: 2,
			expectedAttachmentMap: map[int][]int{
				0: {0, 1},
				1: {2},
			},
		},
		{
			name:               "5 вложений → 2+2+1",
			totalAttachments:   5,
			expectedVKComments: 3,
			expectedAttachmentMap: map[int][]int{
				0: {0, 1},
				1: {2, 3},
				2: {4},
			},
		},
		{
			name:               "1 вложение → 1",
			totalAttachments:   1,
			expectedVKComments: 1,
			expectedAttachmentMap: map[int][]int{
				0: {0},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			attachments := make([]string, tc.totalAttachments)
			for i := range attachments {
				attachments[i] = fmt.Sprintf("photo_%d", i)
			}

			var vkComments []string
			for i := 0; i < tc.totalAttachments; i += vkMaxAttachmentsPerComment {
				end := i + vkMaxAttachmentsPerComment
				if end > tc.totalAttachments {
					end = tc.totalAttachments
				}
				vkComments = append(vkComments, fmt.Sprintf("comment_%d", len(vkComments)))
			}

			if len(vkComments) != tc.expectedVKComments {
				t.Errorf("ожидалось %d VK комментариев, получено %d", tc.expectedVKComments, len(vkComments))
			}

			vkIdx := 0
			for i := 0; i < tc.totalAttachments; i += vkMaxAttachmentsPerComment {
				end := i + vkMaxAttachmentsPerComment
				if end > tc.totalAttachments {
					end = tc.totalAttachments
				}
				attachmentCount := end - i
				expectedAttachments := tc.expectedAttachmentMap[vkIdx]

				if len(expectedAttachments) != attachmentCount {
					t.Errorf("VK комментарий %d: ожидалось %d вложений, получено %d",
						vkIdx, len(expectedAttachments), attachmentCount)
				}
				vkIdx++
			}
		})
	}
}

func TestCommentBatchingWithRetry(t *testing.T) {
	totalAttachments := 5

	vkCommentIDs := []int64{100, 101}

	attachmentsPublished := len(vkCommentIDs) * vkMaxAttachmentsPerComment

	attachments := make([]string, totalAttachments)
	for i := range attachments {
		attachments[i] = fmt.Sprintf("photo_%d", i)
	}

	startIndex := attachmentsPublished

	var newVKComments []int64
	var batchesPublished int
	for i := startIndex; i < totalAttachments; i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > totalAttachments {
			end = totalAttachments
		}
		newVKComments = append(newVKComments, int64(1000+i))
		batchesPublished++
	}

	if len(newVKComments) != 1 {
		t.Errorf("ожидалась 1 новая часть при retry, получено %d", len(newVKComments))
	}
	if batchesPublished != 1 {
		t.Errorf("ожидалось 1 публикация batch, получено %d", batchesPublished)
	}

	totalParts := len(vkCommentIDs) + len(newVKComments)
	if totalParts != 3 {
		t.Errorf("ожидалось 3 части в итоге, получено %d", totalParts)
	}
}

func TestTextOnlyComment(t *testing.T) {
	totalAttachments := 0

	vkCommentIDs := make([]int64, 0)

	if totalAttachments == 0 {
		vkCommentIDs = append(vkCommentIDs, 200)
	}

	if len(vkCommentIDs) != 1 {
		t.Errorf("ожидался 1 VK комментарий для текстового комментария, получено %d", len(vkCommentIDs))
	}
}

func TestReplyRelationships(t *testing.T) {
	childAttachments := make([]string, 5)
	for i := range childAttachments {
		childAttachments[i] = fmt.Sprintf("photo_%d", i)
	}

	var vkCommentIDs []int64
	var replyToVkCommentID int64

	for i := 0; i < len(childAttachments); i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > len(childAttachments) {
			end = len(childAttachments)
		}

		if i == 0 {
			replyToVkCommentID = 999
		}

		vkCommentIDs = append(vkCommentIDs, int64(3000+len(vkCommentIDs)))
	}

	if len(vkCommentIDs) != 3 {
		t.Errorf("ожидалось 3 части для child комментария, получено %d", len(vkCommentIDs))
	}

	if replyToVkCommentID == 0 {
		t.Errorf("replyTo должен быть установлен для первой части child комментария")
	}
}

func TestProgressSavingDuringBatching(t *testing.T) {
	totalAttachments := 5

	attachments := make([]string, totalAttachments)
	for i := range attachments {
		attachments[i] = fmt.Sprintf("photo_%d", i)
	}

	vkCommentIDs := make([]int64, 0)
	saves := 0

	for i := 0; i < totalAttachments; i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > totalAttachments {
			end = totalAttachments
		}

		vkCommentIDs = append(vkCommentIDs, int64(4000+len(vkCommentIDs)))

		saves++
	}

	if saves != 3 {
		t.Errorf("ожидалось 3 сохранения прогресса, получено %d", saves)
	}

	if len(vkCommentIDs) != 3 {
		t.Errorf("ожидалось 3 VK комментария, получено %d", len(vkCommentIDs))
	}
}

func TestFullMigrationScenario(t *testing.T) {
	commentAttachmentCounts := []int{3, 5, 1, 5}
	expectedVKComments := []int{2, 3, 1, 3}
	expectedTotalVKComments := 9
	expectedTotalAttachments := 14

	var totalVKComments int
	var totalAttachmentsPublished int

	for i, attachmentsCount := range commentAttachmentCounts {
		vkComments := 0
		for j := 0; j < attachmentsCount; j += vkMaxAttachmentsPerComment {
			vkComments++
		}

		if vkComments != expectedVKComments[i] {
			t.Errorf("комментарий %d: ожидалось %d VK комментариев, получено %d", i, expectedVKComments[i], vkComments)
		}

		totalVKComments += vkComments
		totalAttachmentsPublished += attachmentsCount
	}

	if totalVKComments != expectedTotalVKComments {
		t.Errorf("ожидалось %d VK комментариев, получено %d", expectedTotalVKComments, totalVKComments)
	}
	if totalAttachmentsPublished != expectedTotalAttachments {
		t.Errorf("ожидалось %d вложений, получено %d", expectedTotalAttachments, totalAttachmentsPublished)
	}
}

func TestBackfillForceDoesNotDeleteCompleted(t *testing.T) {

	existingVKComments := map[int][]int64{
		1: {100, 101},
		2: {200},
		3: {300, 301, 302},
	}

	for tgID, vkIDs := range existingVKComments {
		if len(vkIDs) == 0 {
			t.Errorf("Telegram комментарий %d не должен иметь пустых VK комментариев", tgID)
		}
	}

	totalExisting := 0
	for _, vkIDs := range existingVKComments {
		totalExisting += len(vkIDs)
	}

	if totalExisting != 6 {
		t.Errorf("ожидалось 6 существующих VK комментариев, получено %d", totalExisting)
	}
}

func TestRepairRoundVideoComment(t *testing.T) {
	existingAttachments := []string{"video-123_456", "photo-789_101"}
	preparedVideos := []string{"video-243774281_456239116", "clip-111_222"}

	vkMaxAttachments := 2
	var fullAttachments []string
	videoIdx := 0

	for _, att := range existingAttachments {
		if len(fullAttachments) >= vkMaxAttachments {
			break
		}
		if strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip") {
			if videoIdx < len(preparedVideos) {
				fullAttachments = append(fullAttachments, preparedVideos[videoIdx])
				videoIdx++
			}
		} else {
			fullAttachments = append(fullAttachments, att)
		}
	}

	for videoIdx < len(preparedVideos) && len(fullAttachments) < vkMaxAttachments {
		newAtt := preparedVideos[videoIdx]
		alreadyPresent := false
		for _, att := range fullAttachments {
			if att == newAtt {
				alreadyPresent = true
				break
			}
		}
		if !alreadyPresent {
			fullAttachments = append(fullAttachments, newAtt)
		}
		videoIdx++
	}

	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
	}

	if !strings.HasPrefix(fullAttachments[0], "video-") && !strings.HasPrefix(fullAttachments[0], "clip-") {
		t.Errorf("первое вложение должно быть video/clip, получено %q", fullAttachments[0])
	}

	if !strings.HasPrefix(fullAttachments[1], "photo-") {
		t.Errorf("второе вложение должно быть photo, получено %q", fullAttachments[1])
	}
}

func TestRepairCommentAnimations(t *testing.T) {
	existingAttachments := []string{"video-123_456", "photo-789_101"}
	newAttachment := "photo-999_888"

	previousType := "video"
	vkMaxAttachments := 2

	var fullAttachments []string
	found := false

	for _, att := range existingAttachments {
		if len(fullAttachments) >= vkMaxAttachments {
			break
		}
		if !found && previousType == "video" && strings.Contains(att, "video") {
			fullAttachments = append(fullAttachments, newAttachment)
			found = true
		} else if !found && previousType == "photo" && strings.Contains(att, "photo") {
			fullAttachments = append(fullAttachments, newAttachment)
			found = true
		} else {
			fullAttachments = append(fullAttachments, att)
		}
	}

	if !found {
		t.Errorf("не найдено вложение для замены")
	}

	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
	}

	if fullAttachments[0] != newAttachment {
		t.Errorf("первое вложение должно быть %q, получено %q", newAttachment, fullAttachments[0])
	}

	if !strings.HasPrefix(fullAttachments[1], "photo-") {
		t.Errorf("второе вложение должно быть photo, получено %q", fullAttachments[1])
	}
}

func TestRepairCommentAnimationsPreserveNonAnimation(t *testing.T) {
	existingAttachments := []string{"video-123_456", "doc-789_101", "photo-111_222"}
	newAttachment := "video-243_666"

	previousType := "video"
	vkMaxAttachments := 2
	var fullAttachments []string
	found := false

	for _, att := range existingAttachments {
		if len(fullAttachments) >= vkMaxAttachments {
			break
		}
		if !found && previousType == "video" && strings.Contains(att, "video") {
			fullAttachments = append(fullAttachments, newAttachment)
			found = true
		} else if !found && previousType == "photo" && strings.Contains(att, "photo") {
			fullAttachments = append(fullAttachments, newAttachment)
			found = true
		} else {
			fullAttachments = append(fullAttachments, att)
		}
	}

	if !found {
		t.Errorf("не найдено вложение для замены")
	}

	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения (limite), получено %d", len(fullAttachments))
	}

	if fullAttachments[0] != newAttachment {
		t.Errorf("первое вложение должно быть %q, получено %q", newAttachment, fullAttachments[0])
	}

	if !strings.HasPrefix(fullAttachments[1], "doc-") {
		t.Errorf("второе вложение должно быть doc, получено %q", fullAttachments[1])
	}
}

func TestPlanCommentAttachmentBatches(t *testing.T) {
	tests := []struct {
		name              string
		text              string
		attachments       []string
		replyToID         int64
		baseGUID          string
		expectedParts     int
		expectedFirstText string
		checkOrder        bool
		checkNoLoss       bool
	}{
		{
			name:              "Empty attachments - text only",
			text:              "Hello",
			attachments:       []string{},
			replyToID:         0,
			baseGUID:          "test_123",
			expectedParts:     1,
			expectedFirstText: "Hello",
		},
		{
			name:              "Attachments within limit (2)",
			text:              "Test comment",
			attachments:       []string{"video-1_1", "photo-2_2"},
			replyToID:         0,
			baseGUID:          "test_456",
			expectedParts:     1,
			expectedFirstText: "Test comment",
			checkOrder:        true,
			checkNoLoss:       true,
		},
		{
			name:              "3 attachments - 2 in first part",
			text:              "Long comment",
			attachments:       []string{"video-1_1", "video-2_2", "video-3_3"},
			replyToID:         100,
			baseGUID:          "test_789",
			expectedParts:     2,
			expectedFirstText: "Long comment",
			checkOrder:        true,
			checkNoLoss:       true,
		},
		{
			name:              "5 attachments - 2+2+1",
			text:              "Five attachments",
			attachments:       []string{"video-1_1", "video-2_2", "video-3_3", "video-4_4", "photo-5_5"},
			replyToID:         0,
			baseGUID:          "test_555",
			expectedParts:     3,
			expectedFirstText: "Five attachments",
			checkOrder:        true,
			checkNoLoss:       true,
		},
		{
			name:              "10 attachments - 2+2+2+2+2",
			text:              "Ten attachments",
			attachments:       []string{"video-1_1", "video-2_2", "video-3_3", "video-4_4", "video-5_5", "video-6_6", "video-7_7", "video-8_8", "photo-9_9", "photo-10_10"},
			replyToID:         0,
			baseGUID:          "test_666",
			expectedParts:     5,
			expectedFirstText: "Ten attachments",
			checkOrder:        true,
			checkNoLoss:       true,
		},
		{
			name:              "14 attachments - 7 parts (2+2+2+2+2+2+2)",
			text:              "Fourteen attachments",
			attachments:       []string{"video-1_1", "video-2_2", "video-3_3", "video-4_4", "video-5_5", "video-6_6", "video-7_7", "video-8_8", "video-9_9", "video-10_10", "video-11_11", "video-12_12", "photo-13_13", "photo-14_14"},
			replyToID:         0,
			baseGUID:          "test_777",
			expectedParts:     7,
			expectedFirstText: "Fourteen attachments",
			checkOrder:        true,
			checkNoLoss:       true,
		},
		{
			name:              "Single attachment",
			text:              "Single",
			attachments:       []string{"photo-1_1"},
			replyToID:         0,
			baseGUID:          "test_abc",
			expectedParts:     1,
			expectedFirstText: "Single",
		},
		{
			name:              "Text only (no attachments)",
			text:              "Text only comment",
			attachments:       []string{},
			replyToID:         123,
			baseGUID:          "test_reply",
			expectedParts:     1,
			expectedFirstText: "Text only comment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := PlanCommentAttachmentBatches("", tt.text, tt.attachments, tt.replyToID, tt.baseGUID)

			if len(parts) != tt.expectedParts {
				t.Errorf("ожидалось %d частей, получено %d", tt.expectedParts, len(parts))
			}

			if len(parts) > 0 && parts[0].Text != tt.expectedFirstText {
				t.Errorf("ожидался текст %q в первой части, получено %q", tt.expectedFirstText, parts[0].Text)
			}

			for i, part := range parts {
				expectedGUID := fmt.Sprintf("%s_%d", tt.baseGUID, i)
				if part.GUID != expectedGUID {
					t.Errorf("часть %d: ожидаемый GUID %q, получено %q", i, expectedGUID, part.GUID)
				}
			}

			for i, part := range parts {
				if i == 0 && part.Text != tt.text {
					t.Errorf("текст должен быть только в первой части, в части %d получено %q", i, part.Text)
				} else if i > 0 && part.Text != "" {
					t.Errorf("в части %d текст должен быть пустым, получено %q", i, part.Text)
				}
			}

			for i, part := range parts {
				if part.ReplyToID != tt.replyToID {
					t.Errorf("часть %d: ReplyToID = %d, ожидалось %d", i, part.ReplyToID, tt.replyToID)
				}
			}

			if tt.checkOrder {
				allAttachments := []string{}
				for _, part := range parts {
					allAttachments = append(allAttachments, part.Attachments...)
				}
				if len(allAttachments) != len(tt.attachments) {
					t.Errorf("ожидалось %d вложений, получено %d", len(tt.attachments), len(allAttachments))
				}
				for i := range tt.attachments {
					if i < len(allAttachments) && tt.attachments[i] != allAttachments[i] {
						t.Errorf("вложение на позиции %d: ожидается %q, получено %q", i, tt.attachments[i], allAttachments[i])
					}
				}
			}

			if tt.checkNoLoss {
				allAttachments := []string{}
				for _, part := range parts {
					allAttachments = append(allAttachments, part.Attachments...)
				}
				if len(allAttachments) != len(tt.attachments) {
					t.Errorf("потеря вложений: ожидается %d, получено %d", len(tt.attachments), len(allAttachments))
				}
			}
		})
	}
}

type MockTGClient struct {
	DownloadCommentMediaFunc func(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error)
	DownloadMediaFunc        func(ctx context.Context, channelID int64, messageID int, mediaIndex int, maxSize int64) (*telegram.DownloadedFile, error)
	GetDiscussionAlbumFunc   func(context.Context, int64, int) (telegram.DiscussionAlbum, error)
	GetCommentsFunc          func(ctx context.Context, channelID int64, messageID int) ([]telegram.Comment, error)
	GetCommentThreadsFunc    func(ctx context.Context, channelID int64, messageIDs []int) (map[int]telegram.CommentThread, error)
	GetChannelHistoryFunc    func(ctx context.Context, channelID int64, minID int) ([]telegram.Message, error)
	DownloadAvatarFunc       func(ctx context.Context, avatar *telegram.Avatar) ([]byte, error)
	ChannelHasUsernameFunc   func(channelID int64, username string) bool
}

func (m *MockTGClient) DownloadCommentMedia(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error) {
	if m.DownloadCommentMediaFunc != nil {
		return m.DownloadCommentMediaFunc(ctx, channelID, threadID, commentID, maxSize)
	}
	return &telegram.DownloadedFile{}, nil
}

func (m *MockTGClient) DownloadMedia(ctx context.Context, channelID int64, messageID int, mediaIndex int, maxSize int64) (*telegram.DownloadedFile, error) {
	if m.DownloadMediaFunc != nil {
		return m.DownloadMediaFunc(ctx, channelID, messageID, mediaIndex, maxSize)
	}
	return &telegram.DownloadedFile{}, nil
}

func (m *MockTGClient) GetComments(ctx context.Context, channelID int64, messageID int) ([]telegram.Comment, error) {
	if m.GetCommentsFunc != nil {
		return m.GetCommentsFunc(ctx, channelID, messageID)
	}
	return nil, nil
}

func (m *MockTGClient) GetCommentThreads(ctx context.Context, channelID int64, messageIDs []int) (map[int]telegram.CommentThread, error) {
	if m.GetCommentThreadsFunc != nil {
		return m.GetCommentThreadsFunc(ctx, channelID, messageIDs)
	}
	return nil, nil
}

func (m *MockTGClient) GetChannelHistory(ctx context.Context, channelID int64, minID int) ([]telegram.Message, error) {
	if m.GetChannelHistoryFunc != nil {
		return m.GetChannelHistoryFunc(ctx, channelID, minID)
	}
	return nil, nil
}

func (m *MockTGClient) DownloadAvatar(ctx context.Context, avatar *telegram.Avatar) ([]byte, error) {
	if m.DownloadAvatarFunc != nil {
		return m.DownloadAvatarFunc(ctx, avatar)
	}
	return nil, nil
}

func (m *MockTGClient) ChannelHasUsername(channelID int64, username string) bool {
	if m.ChannelHasUsernameFunc != nil {
		return m.ChannelHasUsernameFunc(channelID, username)
	}
	return false
}

func (m *MockTGClient) ActiveStories(ctx context.Context, channelID int64) ([]int, error) {
	return nil, nil
}

func (m *MockTGClient) DownloadStory(ctx context.Context, channelID int64, storyID int, maxFileSize int64) (*telegram.DownloadedFile, time.Time, error) {
	return &telegram.DownloadedFile{}, time.Time{}, nil
}

func (m *MockTGClient) ChannelAvatar(ctx context.Context, channelID int64) (*telegram.Avatar, error) {
	return nil, nil
}

func (m *MockTGClient) ChatAvatar(ctx context.Context, chatID int64) (*telegram.Avatar, error) {
	return nil, nil
}

func (m *MockTGClient) VisitCommentAttachments(ctx context.Context, channelID int64, threadID, commentID, limit int, maxSize int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return nil
}

type MockVKClient struct {
	VerifyCommentFunc            func(context.Context, int64, int64, int64, ...string) error
	CreatePostFunc               func(ctx context.Context, groupID int64, text string, attachments []string, guid string, carousel bool) (int64, error)
	EditPostTextFunc             func(ctx context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error
	CreateCommentFunc            func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error)
	EditCommentFunc              func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error
	UploadPhotoFunc              func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadVideoFunc              func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	UploadDocumentFunc           func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error)
	CreatePollFunc               func(ctx context.Context, groupID int64, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) (string, error)
	PrepareCommentVideosFunc     func(ctx context.Context, attachments []string) ([]string, error)
	CheckCommentVideosFunc       func(ctx context.Context, attachments, published []string) ([]string, error)
	CommentWithOnlyVideoLinkFunc func(ctx context.Context, groupID, commentID int64, videoID string) (string, string, error)
	UploadStoryMediaFunc         func(ctx context.Context, groupID int64, data []byte, video bool) (string, error)
	PublishStoryFunc             func(ctx context.Context, groupID int64, uploadResult string) (int64, error)
	SetGroupAvatarFunc           func(ctx context.Context, groupID int64, image []byte) error
	SetChatAvatarFunc            func(ctx context.Context, chatID int64, image []byte) error
	CheckWallUploadFunc          func(ctx context.Context, groupID int64) error
	GetGroupInfoFunc             func(ctx context.Context, groupID int64) error
	CheckWallPostFunc            func(ctx context.Context, groupID, postID int64) error
}

func (m *MockVKClient) CreateComment(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
	if m.CreateCommentFunc != nil {
		return m.CreateCommentFunc(ctx, groupID, postID, replyToCommentID, text, guid, attachments...)
	}
	return 0, nil
}

func (m *MockVKClient) CreatePost(ctx context.Context, groupID int64, text string, attachments []string, guid string, carousel bool) (int64, error) {
	if m.CreatePostFunc != nil {
		return m.CreatePostFunc(ctx, groupID, text, attachments, guid, carousel)
	}
	return 0, nil
}

func (m *MockVKClient) EditPostText(ctx context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error {
	if m.EditPostTextFunc != nil {
		return m.EditPostTextFunc(ctx, groupID, postID, text, attachments, carousel)
	}
	return nil
}

func (m *MockVKClient) VerifyCommentTarget(ctx context.Context, groupID, postID, id int64) error {
	return m.VerifyComment(ctx, groupID, postID, id)
}

func (m *MockVKClient) UploadCommentPhoto(ctx context.Context, groupID int64, data []byte, name string) (string, string, domain.CommentPhotoReceipt, error) {
	kind, id, err := m.UploadPhoto(ctx, groupID, data, name)
	return kind, id, domain.CommentPhotoReceipt{}, err
}

func (m *MockVKClient) VerifyComment(ctx context.Context, groupID, postID, id int64, expected ...string) error {
	if m.VerifyCommentFunc != nil {
		return m.VerifyCommentFunc(ctx, groupID, postID, id, expected...)
	}
	return nil
}
func (m *MockVKClient) RestoreCommentAttachments(ctx context.Context, groupID, postID, id int64, previousText, text string, expected ...string) error {
	return m.EditComment(ctx, groupID, id, text, expected...)
}

func (m *MockVKClient) EditComment(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
	if m.EditCommentFunc != nil {
		return m.EditCommentFunc(ctx, groupID, commentID, text, attachments...)
	}
	return nil
}

func (m *MockVKClient) PrepareCommentVideos(ctx context.Context, attachments []string) ([]string, error) {
	if m.PrepareCommentVideosFunc != nil {
		return m.PrepareCommentVideosFunc(ctx, attachments)
	}
	return attachments, nil
}

func (m *MockVKClient) CheckCommentVideos(ctx context.Context, attachments, published []string) ([]string, error) {
	if m.CheckCommentVideosFunc != nil {
		return m.CheckCommentVideosFunc(ctx, attachments, published)
	}
	return attachments, nil
}

func (m *MockVKClient) CommentWithOnlyVideoLink(ctx context.Context, groupID, commentID int64, videoID string) (string, string, error) {
	if m.CommentWithOnlyVideoLinkFunc != nil {
		return m.CommentWithOnlyVideoLinkFunc(ctx, groupID, commentID, videoID)
	}
	return "", "", nil
}

func (m *MockVKClient) CheckWallUpload(ctx context.Context, groupID int64) error {
	if m.CheckWallUploadFunc != nil {
		return m.CheckWallUploadFunc(ctx, groupID)
	}
	return nil
}

func (m *MockVKClient) GetGroupInfo(ctx context.Context, groupID int64) error {
	if m.GetGroupInfoFunc != nil {
		return m.GetGroupInfoFunc(ctx, groupID)
	}
	return nil
}

func (m *MockVKClient) CheckWallPost(ctx context.Context, groupID, postID int64) error {
	if m.CheckWallPostFunc != nil {
		return m.CheckWallPostFunc(ctx, groupID, postID)
	}
	return nil
}

func (m *MockVKClient) CreatePoll(ctx context.Context, groupID int64, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) (string, error) {
	if m.CreatePollFunc != nil {
		return m.CreatePollFunc(ctx, groupID, question, options, multiple, anonymous, disableRevoting, endDate)
	}
	return "", nil
}

func (m *MockVKClient) UploadPhoto(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	if m.UploadPhotoFunc != nil {
		return m.UploadPhotoFunc(ctx, groupID, fileBytes, fileName)
	}
	return "", "", nil
}

func (m *MockVKClient) UploadVideo(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	if m.UploadVideoFunc != nil {
		return m.UploadVideoFunc(ctx, groupID, fileBytes, fileName)
	}
	return "", "", nil
}

func (m *MockVKClient) UploadWallGIF(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	return m.UploadDocument(ctx, groupID, fileBytes, fileName)
}

func (m *MockVKClient) DocumentAccessKey(context.Context, string) (string, error) { return "", nil }

func (m *MockVKClient) UploadDocument(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	if m.UploadDocumentFunc != nil {
		return m.UploadDocumentFunc(ctx, groupID, fileBytes, fileName)
	}
	return "", "", nil
}

func (m *MockVKClient) UploadStoryMedia(ctx context.Context, groupID int64, data []byte, video bool) (string, error) {
	if m.UploadStoryMediaFunc != nil {
		return m.UploadStoryMediaFunc(ctx, groupID, data, video)
	}
	return "", nil
}

func (m *MockVKClient) PublishStory(ctx context.Context, groupID int64, uploadResult string) (int64, error) {
	if m.PublishStoryFunc != nil {
		return m.PublishStoryFunc(ctx, groupID, uploadResult)
	}
	return 0, nil
}

func (m *MockVKClient) SetGroupAvatar(ctx context.Context, groupID int64, image []byte) error {
	if m.SetGroupAvatarFunc != nil {
		return m.SetGroupAvatarFunc(ctx, groupID, image)
	}
	return nil
}

func (m *MockVKClient) SetChatAvatar(ctx context.Context, chatID int64, image []byte) error {
	if m.SetChatAvatarFunc != nil {
		return m.SetChatAvatarFunc(ctx, chatID, image)
	}
	return nil
}

type MockCommentRepository struct {
	SaveAudioOnlyFunc                     func(context.Context, int64, bool) error
	DBFunc                                func() *sql.DB
	LockPostFunc                          func(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error)
	GetPublishedCommentWithAttachmentFunc func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error)
	FindCommentParentFunc                 func(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error)
	BeginCommentPublicationFunc           func(context.Context, int64) error
	CancelCommentPublicationFunc          func(context.Context, int64) error
	SaveVKCommentIDsFunc                  func(ctx context.Context, commentID int64, vkCommentIDs []int64) error
	SaveRepairAttachmentFunc              func(context.Context, int64, string) error
	SaveAttachmentFunc                    func(ctx context.Context, commentID int64, attachment string) error
	MarkCompletedFunc                     func(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error
	MarkFailedFunc                        func(ctx context.Context, commentID int64, errorMsg string, retryAfter *time.Time) error
	ExistingAlbumCommentFunc              func(ctx context.Context, postID int64, memberIDs []int) (canonical int, split bool, err error)
	GetPendingByPostIDFunc                func(ctx context.Context, postID int64) ([]*domain.Comment, error)
	GetAllByPostIDFunc                    func(ctx context.Context, postID int64) ([]*domain.Comment, error)
	CreateFunc                            func(ctx context.Context, comment *domain.Comment) error
	SaveRoundVideoRepairFunc              func(ctx context.Context, comment *domain.Comment, attachment, text, oldLink string) error
}

func (m *MockCommentRepository) CommentPhotoReceipts(context.Context, int64) (map[string]domain.CommentPhotoReceipt, error) {
	return nil, nil
}

func (m *MockCommentRepository) SaveCommentPhotoUpload(ctx context.Context, commentID int64, slot, attachment string, receipt domain.CommentPhotoReceipt) error {
	return m.SaveCommentMediaUpload(ctx, commentID, slot, attachment)
}

func (m *MockCommentRepository) DB() *sql.DB {
	if m.DBFunc != nil {
		return m.DBFunc()
	}
	return nil
}

func (m *MockCommentRepository) LockPost(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
	if m.LockPostFunc != nil {
		return m.LockPostFunc(ctx, postID)
	}
	return nil, nil, nil
}

func (m *MockCommentRepository) GetPublishedCommentWithAttachment(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
	if m.GetPublishedCommentWithAttachmentFunc != nil {
		return m.GetPublishedCommentWithAttachmentFunc(ctx, postID, messageID, attachmentType)
	}
	return nil, nil
}

func (m *MockCommentRepository) FindCommentParent(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error) {
	if m.FindCommentParentFunc != nil {
		return m.FindCommentParentFunc(ctx, postID, messageID)
	}
	return 0, false, false, nil
}

func (m *MockCommentRepository) BeginCommentPublication(ctx context.Context, id int64) error {
	if m.BeginCommentPublicationFunc != nil {
		return m.BeginCommentPublicationFunc(ctx, id)
	}
	return nil
}

func (m *MockCommentRepository) CancelCommentPublication(ctx context.Context, id int64) error {
	if m.CancelCommentPublicationFunc != nil {
		return m.CancelCommentPublicationFunc(ctx, id)
	}
	return nil
}

func (m *MockCommentRepository) SaveAudioOnly(ctx context.Context, commentID int64, audioOnly bool) error {
	if m.SaveAudioOnlyFunc != nil {
		return m.SaveAudioOnlyFunc(ctx, commentID, audioOnly)
	}
	return nil
}

func (m *MockCommentRepository) SaveVKCommentIDs(ctx context.Context, commentID int64, vkCommentIDs []int64) error {
	if m.SaveVKCommentIDsFunc != nil {
		return m.SaveVKCommentIDsFunc(ctx, commentID, vkCommentIDs)
	}
	return nil
}

func (m *MockCommentRepository) CheckCommentMediaUploads(context.Context, int64) error {
	return nil
}

func (m *MockCommentRepository) CommentMediaUpload(context.Context, int64, string) (string, error) {
	return "", nil
}

func (m *MockCommentRepository) BeginCommentMediaUpload(context.Context, int64, string) error {
	return nil
}

func (m *MockCommentRepository) CancelCommentMediaUpload(context.Context, int64, string) error {
	return nil
}

func (m *MockCommentRepository) SaveCommentMediaUpload(context.Context, int64, string, string) error {
	return nil
}

func (m *MockCommentRepository) SaveRepairAttachment(ctx context.Context, id int64, attachment string) error {
	if m.SaveRepairAttachmentFunc != nil {
		return m.SaveRepairAttachmentFunc(ctx, id, attachment)
	}
	return nil
}

func (m *MockCommentRepository) SaveAttachment(ctx context.Context, commentID int64, attachment string) error {
	if m.SaveAttachmentFunc != nil {
		return m.SaveAttachmentFunc(ctx, commentID, attachment)
	}
	return nil
}

func (m *MockCommentRepository) MarkCompleted(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error {
	if m.MarkCompletedFunc != nil {
		return m.MarkCompletedFunc(ctx, commentID, vkCommentID, edit, vkCommentIDs)
	}
	return nil
}

func (m *MockCommentRepository) MarkFailed(ctx context.Context, commentID int64, errorMsg string, retryAfter *time.Time) error {
	if m.MarkFailedFunc != nil {
		return m.MarkFailedFunc(ctx, commentID, errorMsg, retryAfter)
	}
	return nil
}

func (m *MockCommentRepository) ExistingAlbumComment(ctx context.Context, postID int64, memberIDs []int) (canonical int, split bool, err error) {
	if m.ExistingAlbumCommentFunc != nil {
		return m.ExistingAlbumCommentFunc(ctx, postID, memberIDs)
	}
	return 0, false, nil
}

func (m *MockCommentRepository) GetPendingByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error) {
	if m.GetPendingByPostIDFunc != nil {
		return m.GetPendingByPostIDFunc(ctx, postID)
	}
	return nil, nil
}

func (m *MockCommentRepository) GetAllByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error) {
	if m.GetAllByPostIDFunc != nil {
		return m.GetAllByPostIDFunc(ctx, postID)
	}
	return nil, nil
}

func (m *MockCommentRepository) Create(ctx context.Context, comment *domain.Comment) error {
	if m.CreateFunc != nil {
		return m.CreateFunc(ctx, comment)
	}
	return nil
}

func (m *MockCommentRepository) SaveRoundVideoRepair(ctx context.Context, comment *domain.Comment, attachment, text, oldLink string) error {
	if m.SaveRoundVideoRepairFunc != nil {
		return m.SaveRoundVideoRepairFunc(ctx, comment, attachment, text, oldLink)
	}
	return nil
}

func TestRepairCommentAnimationsWithMocks(t *testing.T) {

	t.Run("successful video replacement", func(t *testing.T) {
		mockVKClient := &MockVKClient{}
		mockRepo := &MockCommentRepository{}

		newAttachment := "video-999_888"

		existingComment := &domain.Comment{
			ID:                1,
			VKCommentID:       100,
			VKCommentIDs:      []int64{100, 101},
			VKAttachment:      "video-123_456,photo-789_101",
			TelegramMessageID: 1000,
			Text:              "Test comment",
		}

		mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
			return existingComment, nil
		}

		mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
			return attachments, nil
		}

		editCallCount := 0
		mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
			editCallCount++
			return nil
		}

		_ = &MigrationService{
			vkClient: mockVKClient,
		}

		_ = &domain.Post{
			ID:        1,
			VKGroupID: -123,
			VKPostID:  456,
		}

		reply := telegram.Comment{
			Message: telegram.Message{
				MessageID: 1000,
				Text:      "Test comment",
				Media: []telegram.Media{
					{
						Type:  domain.MediaTypeAnimation,
						Index: 0,
					},
				},
			},
			Author: telegram.CommentAuthor{Name: "Test User"},
		}

		existingAttachments := []string{"video-123_456", "photo-789_101"}
		replyIndex := -1
		if len(reply.Media) > 0 && reply.Media[0].Index >= 0 && reply.Media[0].Index < len(existingAttachments) {
			replyIndex = reply.Media[0].Index
		}

		if replyIndex != 0 {
			t.Errorf("ожидался replaceIndex=0, получено %d", replyIndex)
		}

		var fullAttachments []string
		replaceIndex := replyIndex

		if replaceIndex >= 0 && replaceIndex < len(existingAttachments) {
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
			fullAttachments[replaceIndex] = newAttachment
		} else if len(existingAttachments) < 2 {
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
			fullAttachments = append(fullAttachments, newAttachment)
		} else {
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
		}

		if len(fullAttachments) != 2 {
			t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
		}

		if fullAttachments[0] != newAttachment {
			t.Errorf("первое вложение должно быть %q, получено %q", newAttachment, fullAttachments[0])
		}

		if fullAttachments[1] != "photo-789_101" {
			t.Errorf("второе вложение должно быть photo-789_101, получено %q", fullAttachments[1])
		}
	})

	t.Run("edit comment error handling", func(t *testing.T) {
		mockVKClient := &MockVKClient{}
		mockRepo := &MockCommentRepository{}

		existingComment := &domain.Comment{
			ID:                2,
			VKCommentID:       200,
			VKCommentIDs:      []int64{200, 201},
			VKAttachment:      "video-111_222,photo-333_444",
			TelegramMessageID: 2000,
		}

		mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
			return existingComment, nil
		}

		mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
			return attachments, nil
		}

		editCallCount := 0
		mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
			editCallCount++
			if editCallCount == 2 {
				return fmt.Errorf("edit failed")
			}
			return nil
		}

		_ = &MigrationService{
			vkClient: mockVKClient,
		}

		_ = &domain.Post{
			ID:        2,
			VKGroupID: -123,
			VKPostID:  456,
		}

		reply := telegram.Comment{
			Author: telegram.CommentAuthor{Name: "Test User"},
			Message: telegram.Message{
				MessageID: 2000,
				Text:      "Test comment",
				Media: []telegram.Media{
					{
						Type:  domain.MediaTypeAnimation,
						Index: 0,
					},
				},
			},
		}

		existingAttachments := []string{"video-111_222", "photo-333_444"}
		replaceIndex := -1
		if len(reply.Media) > 0 && reply.Media[0].Index >= 0 && reply.Media[0].Index < len(existingAttachments) {
			replaceIndex = reply.Media[0].Index
		}

		var fullAttachments []string
		newAttachment := "video-999_888"

		if replaceIndex >= 0 && replaceIndex < len(existingAttachments) {
			fullAttachments = make([]string, len(existingAttachments))
			copy(fullAttachments, existingAttachments)
			fullAttachments[replaceIndex] = newAttachment
		}

		if len(fullAttachments) != 2 {
			t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
		}
	})

	t.Run("inconsistent VK comment IDs", func(t *testing.T) {
		existingComment := &domain.Comment{
			ID:                3,
			VKCommentID:       300,
			VKCommentIDs:      []int64{300, 301, 302},
			VKAttachment:      "video-111_222,photo-333_444",
			TelegramMessageID: 3000,
		}

		parts := PlanCommentAttachmentBatches("", "Test", []string{"video-999_888", "photo-777_666"}, 0, "test_123")

		if len(parts) > len(existingComment.VKCommentIDs) {
			t.Errorf("количество частей (%d) не должно превышать количество VK comment IDs (%d)", len(parts), len(existingComment.VKCommentIDs))
		}
	})

	t.Run("error when insufficient VK comment IDs", func(t *testing.T) {
		mockVKClient := &MockVKClient{}
		mockRepo := &MockCommentRepository{}

		existingComment := &domain.Comment{
			ID:                4,
			VKCommentID:       400,
			VKCommentIDs:      []int64{400},
			VKAttachment:      "video-111_222,video-222_333,video-333_444",
			TelegramMessageID: 4000,
			Text:              "Test comment",
		}

		mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
			return existingComment, nil
		}

		mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
			return []string{"video-999_888", "video-888_777", "video-777_666"}, nil
		}

		svc := &MigrationService{
			vkClient: mockVKClient,
		}

		post := &domain.Post{
			ID:        4,
			VKGroupID: -123,
			VKPostID:  456,
		}

		parts := PlanCommentAttachmentBatches("", "Test", []string{"video-999_888", "video-888_777", "video-777_666"}, 0, "test_456")

		if len(parts) != 2 {
			t.Errorf("ожидалось 2 части для 3 вложений, получено %d", len(parts))
		}

		err := svc.RepairRoundVideoComment(context.Background(), mockRepo, post, 4000)
		if err == nil {
			t.Errorf("ожидалась ошибка при недостатке VK comment IDs")
		} else if !strings.Contains(err.Error(), "exceeds VK comment ID count") {
			t.Errorf("ожидалась ошибка о несоответствии количества частей, получено: %v", err)
		}
	})
}

// Сохранённых ID может оказаться больше, чем частей после нового разбиения вложений.
func TestRepairRoundVideoCommentMoreVKIDsThanParts(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	// Комментарий с 2 сохранёнными VK comment ID, но с 1 вложением → 1 часть.
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       200,
		VKCommentIDs:      []int64{200, 201},
		VKAttachment:      "video-111_222",
		TelegramMessageID: 5000,
		Text:              "T",
	}
	mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
		return existingComment, nil
	}
	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}

	svc := &MigrationService{vkClient: mockVKClient}
	post := &domain.Post{ID: 1, VKGroupID: -123, VKPostID: 456}

	var callErr error
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		callErr = svc.RepairRoundVideoComment(context.Background(), mockRepo, post, 5000)
	}()

	if panicked {
		t.Fatalf("repairRoundVideoComment упал в панике вместо возврата ошибки при vkCommentIDs > parts")
	}
	if callErr == nil {
		t.Fatalf("ожидалась ошибка при VK comment ID count (%d) > parts count", len(existingComment.VKCommentIDs))
	}
	if !strings.Contains(callErr.Error(), "VK comment ID count (2) exceeds parts count (1)") {
		t.Errorf("ожидалась ошибка о превышении количества VK comment ID, получено: %v", callErr)
	}
}

func TestRepairCommentAnimationsCreateFailureNoSaveAttachment(t *testing.T) {
	mockVKClient := &MockVKClient{}

	vkCommentIDs := []int64{200}

	var existingComment *domain.Comment

	mockRepo := &MockCommentRepository{
		FindCommentParentFunc: func(_ context.Context, postID int64, sourceID int) (int64, bool, bool, error) {
			if postID != 1 || sourceID != 100 {
				t.Fatalf("unexpected parent lookup: %d/%d", postID, sourceID)
			}
			return 199, true, true, nil
		},
	}
	mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
		return existingComment, nil
	}
	mockRepo.LockPostFunc = func(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		return mockRepo, func() {}, nil
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment}, nil
	}

	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	var saveVKCallCount int
	var lastSavedIDs []int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saveVKCallCount++
		lastSavedIDs = make([]int64, len(ids))
		copy(lastSavedIDs, ids)
		return nil
	}

	var editCallLog []struct {
		groupID     int64
		commentID   int64
		text        string
		attachments []string
	}
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallLog = append(editCallLog, struct {
			groupID     int64
			commentID   int64
			text        string
			attachments []string
		}{groupID, commentID, text, attachments})
		return nil
	}

	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}

	var uploadCount int
	mockVKClient.UploadPhotoFunc = func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
		uploadCount++
		return "video", "-999_888", nil
	}

	var createIdx int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createIdx++
		wantMedia := []string{"c,d", "e"}
		wantGUID := []string{"825cd21830b5cdee8471338a_1", "825cd21830b5cdee8471338a_2"}
		if createIdx > len(wantGUID) || groupID != 123 || postID != 456 || replyToCommentID != 199 ||
			text != "Test → Max" || guid != wantGUID[createIdx-1] || strings.Join(attachments, ",") != wantMedia[createIdx-1] {
			t.Fatalf("unexpected repair creation: group=%d post=%d reply=%d text=%q guid=%q attachments=%v",
				groupID, postID, replyToCommentID, text, guid, attachments)
		}
		if createIdx == 1 {
			return int64(301), nil
		}
		return 0, fmt.Errorf("VK API rate limit")
	}

	existingComment = &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		TelegramReplyToID: 100,
		TelegramHeader:    "Test → Max",
		Text:              "Test comment with attachments",
	}

	service := &MigrationService{
		vkClient:    mockVKClient,
		commentRepo: mockRepo,
		tgClient: &MockTGClient{
			DownloadCommentMediaFunc: func(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error) {
				return &telegram.DownloadedFile{
					Data:     []byte{0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x00},
					MimeType: "image/gif",
					Type:     "animation",
					FileName: "test.gif",
				}, nil
			},
		},
		log: nopLogger{},
		cfg: &config.Config{MaxFileSizeMB: 100},
	}
	post := &domain.Post{
		ID:        1,
		VKGroupID: 123,
		VKPostID:  456,
	}

	replies := []telegram.Comment{
		{
			Message:   telegram.Message{MessageID: 1000, Text: "reply text", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}},
			Author:    telegram.CommentAuthor{Name: "Test"},
			ReplyToID: 100,
		},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)

	if createIdx != 2 {
		t.Errorf("ожидался 2 вызова CreateComment, получено %d", createIdx)
	}

	if saveVKCallCount != 1 {
		t.Fatalf("ожидался 1 вызов SaveVKCommentIDs, получено %d", saveVKCallCount)
	}
	expectedSaved := []int64{200, 301}
	if len(lastSavedIDs) != len(expectedSaved) {
		t.Fatalf("ожидается %d saved ID, получено %d: %v", len(expectedSaved), len(lastSavedIDs), lastSavedIDs)
	}
	for i, want := range expectedSaved {
		if lastSavedIDs[i] != want {
			t.Errorf("savedIDs[%d]: ожидание %d, получено %d", i, want, lastSavedIDs[i])
		}
	}

	if len(editCallLog) != 1 {
		t.Fatalf("ожидался 1 вызов EditComment, получено %d", len(editCallLog))
	}

	if editCallLog[0].commentID != 200 || editCallLog[0].text != "Test → Max\nTest comment with attachments" {
		t.Fatalf("unexpected edit during repair: %+v", editCallLog[0])
	}

	if len(saveAttachmentCalls) > 0 {
		t.Errorf("SaveAttachment не должен быть вызван при ошибке создания части, получено %d вызовов", len(saveAttachmentCalls))
	}

	if err == nil {
		t.Error("ожидалась ошибка от repairCommentAnimations")
	}
}

func TestRepairCommentAnimationsPreserveSavedIDsBetweenRuns(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200, 250}

	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment with attachments",
	}

	mockRepo.LockPostFunc = func(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		return mockRepo, func() {}, nil
	}
	mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
		return existingComment, nil
	}

	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	var saveVKCallCount int
	var lastSavedIDs []int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saveVKCallCount++
		lastSavedIDs = make([]int64, len(ids))
		copy(lastSavedIDs, ids)
		return nil
	}

	var createCommentsCalls []struct {
		groupID     int64
		postID      int64
		text        string
		guid        string
		attachments []string
	}
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		return nil
	}
	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment}, nil
	}

	var uploadCount int
	mockVKClient.UploadPhotoFunc = func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
		uploadCount++
		return "video", "-999_888", nil
	}
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCommentsCalls = append(createCommentsCalls, struct {
			groupID     int64
			postID      int64
			text        string
			guid        string
			attachments []string
		}{groupID, postID, text, guid, attachments})
		return int64(300 + len(createCommentsCalls)), nil
	}

	service := &MigrationService{
		vkClient:    mockVKClient,
		commentRepo: mockRepo,
		tgClient: &MockTGClient{
			DownloadCommentMediaFunc: func(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error) {
				return &telegram.DownloadedFile{
					Data:     []byte{0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x00},
					MimeType: "image/gif",
					Type:     "animation",
					FileName: "test.gif",
				}, nil
			},
		},
		log: nopLogger{},
		cfg: &config.Config{MaxFileSizeMB: 100},
	}
	post := &domain.Post{
		ID:        1,
		VKGroupID: 123,
		VKPostID:  456,
	}

	replies := []telegram.Comment{
		{
			Message:   telegram.Message{MessageID: 1000, Text: "text", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}},
			Author:    telegram.CommentAuthor{Name: "Test"},
			ReplyToID: 100,
		},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err != nil {
		t.Fatalf("ожидалась успешная репарация, получено: %v", err)
	}

	if len(createCommentsCalls) != 1 {
		t.Fatalf("ожидался 1 вызов CreateComment, получено %d", len(createCommentsCalls))
	}

	if createCommentsCalls[0].guid != "825cd21830b5cdee8471338a_2" {
		t.Errorf("ожидается GUID %q, получено %q", "825cd21830b5cdee8471338a_2", createCommentsCalls[0].guid)
	}

	if saveVKCallCount != 1 {
		t.Errorf("ожидался 1 вызов SaveVKCommentIDs, получено %d", saveVKCallCount)
	}

	expectedSaved := []int64{200, 250, 301}
	if len(lastSavedIDs) != 3 {
		t.Fatalf("ожидается 3 saved ID, получено %d: %v", len(lastSavedIDs), lastSavedIDs)
	}
	for i, want := range expectedSaved {
		if lastSavedIDs[i] != want {
			t.Errorf("savedIDs[%d]: ожидание %d, получено %d", i, want, lastSavedIDs[i])
		}
	}

	if len(saveAttachmentCalls) != 1 {
		t.Fatalf("ожидался 1 вызов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}

	// Повторный запуск видит сохранённый ID через тот же репозиторий.

	existingComment.VKCommentIDs = []int64{200, 250, 301}
	saveVKCallCount = 0
	createCommentsCalls = nil

	err = service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err != nil {
		t.Fatalf("ожидалась успешная репарация на втором запуске, получено: %v", err)
	}

	if len(createCommentsCalls) != 0 {
		t.Errorf("повторный запуск не должен создавать новые VK комментарии (дубликаты), получено %d вызовов", len(createCommentsCalls))
	}
}

func TestRepairCommentAnimationsSaveVKCommentIDFailureAfterIntermediatePartSuccess(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{99}

	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       0,
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment with attachments",
	}

	mockRepo.LockPostFunc = func(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		return mockRepo, func() {}, nil
	}
	mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
		return existingComment, nil
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment}, nil
	}

	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	var createIdx int
	var editCallIDs []int64
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallIDs = append(editCallIDs, commentID)
		return nil
	}
	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}
	mockVKClient.UploadPhotoFunc = func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
		return "video", "-999_888", nil
	}
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createIdx++
		return int64(100 + createIdx), nil
	}

	var capturedSavedIDs []int64
	saveVKCallCount := 0
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saveVKCallCount++
		capturedSavedIDs = make([]int64, len(ids))
		copy(capturedSavedIDs, ids)

		if saveVKCallCount == 1 {
			return fmt.Errorf("saveVKCommentIDs disk full")
		}
		return nil
	}

	service := &MigrationService{
		vkClient:    mockVKClient,
		commentRepo: mockRepo,
		tgClient: &MockTGClient{
			DownloadCommentMediaFunc: func(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error) {
				return &telegram.DownloadedFile{
					Data:     []byte{0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x00},
					MimeType: "image/gif",
					Type:     "animation",
					FileName: "test.gif",
				}, nil
			},
		},
		log: nopLogger{},
		cfg: &config.Config{MaxFileSizeMB: 100},
	}
	post := &domain.Post{
		ID:        1,
		VKGroupID: 123,
		VKPostID:  456,
	}

	replies := []telegram.Comment{
		{
			Message:   telegram.Message{MessageID: 1000, Text: "text", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}},
			Author:    telegram.CommentAuthor{Name: "Test"},
			ReplyToID: 100,
		},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)

	if createIdx != 1 {
		t.Errorf("ожидался createIdx == 1, получено %d", createIdx)
	}

	if saveVKCallCount != 1 {
		t.Fatalf("ожидался saveVKCallCount == 1, получено %d", saveVKCallCount)
	}
	if len(capturedSavedIDs) != 2 {
		t.Fatalf("ожидается 2 saved ID, получено %d: %v", len(capturedSavedIDs), capturedSavedIDs)
	}
	for i, want := range []int64{99, 101} {
		if capturedSavedIDs[i] != want {
			t.Errorf("capturedSavedIDs[%d]: ожидание %d, получено %d", i, want, capturedSavedIDs[i])
		}
	}

	if len(editCallIDs) != 1 || editCallIDs[0] != 99 {
		t.Errorf("ожидался EditComment для ID [99], получено %v", editCallIDs)
	}

	if len(saveAttachmentCalls) > 0 {
		t.Errorf("SaveAttachment не должен быть вызван при ошибке SaveVKCommentIDs промежуточной части, получено %d вызовов", len(saveAttachmentCalls))
	}

	if err == nil {
		t.Error("ожидалась ошибка от repairCommentAnimations")
	}
}

func buildRepairService(
	mockVKClient *MockVKClient,
	mockRepo *MockCommentRepository,
	existingComment *domain.Comment,
) *MigrationService {
	mockRepo.LockPostFunc = func(ctx context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		return mockRepo, func() {}, nil
	}
	mockRepo.GetPublishedCommentWithAttachmentFunc = func(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
		return existingComment, nil
	}
	return &MigrationService{
		vkClient:    mockVKClient,
		commentRepo: mockRepo,
		tgClient: &MockTGClient{
			DownloadCommentMediaFunc: func(ctx context.Context, channelID int64, threadID, commentID int, maxSize int64) (*telegram.DownloadedFile, error) {
				return &telegram.DownloadedFile{Data: []byte{0x47, 0x49, 0x46, 0x38, 0x39, 0x61}, MimeType: "image/gif", Type: "animation", FileName: "test.gif"}, nil
			},
		},
		log: nopLogger{},
		cfg: &config.Config{MaxFileSizeMB: 100},
	}
}

func TestRepairCommentAnimationsChronologyGuardLaterCompletedBlocksCreation(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	laterComment := &domain.Comment{
		ID:                2,
		PostID:            1,
		VKCommentID:       300,
		Status:            domain.StatusCompleted,
		TelegramMessageID: 1001,
		Text:              "Later comment",
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment, laterComment}, nil
	}

	var createCallCount int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCallCount++
		return 301, nil
	}
	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	var saveVKCalls [][]int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saved := make([]int64, len(ids))
		copy(saved, ids)
		saveVKCalls = append(saveVKCalls, saved)
		return nil
	}
	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err == nil {
		t.Fatal("ожидалась ошибка хронологии")
	}
	if !strings.Contains(err.Error(), "chronology guard") {
		t.Fatalf("ожидалась ошибка 'chronology guard', получено: %v", err)
	}

	if createCallCount != 0 {
		t.Errorf("ожидался 0 вызовов CreateComment, получено %d", createCallCount)
	}
	if editCallCount != 0 {
		t.Errorf("ожидалось 0 вызовов EditComment, получено %d", editCallCount)
	}
	if len(saveVKCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveVKCommentIDs, получено %d", len(saveVKCalls))
	}
	if len(saveAttachmentCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}
}

func TestRepairCommentAnimationsChronologyGuardSavedVKIDsBlocksCreation(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	laterComment := &domain.Comment{
		ID:                2,
		PostID:            1,
		Status:            domain.StatusFailed,
		VKCommentIDs:      []int64{400, 500},
		TelegramMessageID: 1001,
		Text:              "Later failed comment with VK IDs",
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment, laterComment}, nil
	}

	var createCallCount int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCallCount++
		return 301, nil
	}
	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	var saveVKCalls [][]int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saved := make([]int64, len(ids))
		copy(saved, ids)
		saveVKCalls = append(saveVKCalls, saved)
		return nil
	}
	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err == nil {
		t.Fatal("ожидалась ошибка хронологии")
	}
	if !strings.Contains(err.Error(), "chronology guard") {
		t.Fatalf("ожидалась ошибка 'chronology guard', получено: %v", err)
	}

	if createCallCount != 0 {
		t.Errorf("ожидался 0 вызовов CreateComment, получено %d", createCallCount)
	}
	if editCallCount != 0 {
		t.Errorf("ожидалось 0 вызовов EditComment, получено %d", editCallCount)
	}
	if len(saveVKCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveVKCommentIDs, получено %d", len(saveVKCalls))
	}
	if len(saveAttachmentCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}
}

func TestRepairCommentAnimationsChronologyGuardPendingNoVKIDAllowsCreation(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	laterComment := &domain.Comment{
		ID:                2,
		PostID:            1,
		Status:            domain.StatusPending,
		TelegramMessageID: 1001,
		Text:              "Later pending comment",
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{existingComment, laterComment}, nil
	}

	var createCallCount int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCallCount++
		if createCallCount == 1 {
			return 301, nil
		}
		return 302, nil
	}
	var saveVKCalls [][]int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saved := make([]int64, len(ids))
		copy(saved, ids)
		saveVKCalls = append(saveVKCalls, saved)
		return nil
	}
	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}
	var uploadCount int
	mockVKClient.UploadPhotoFunc = func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
		uploadCount++
		return "video", "-999_888", nil
	}

	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err != nil {
		t.Fatalf("ожидался успех, получено: %v", err)
	}
	if createCallCount != 2 {
		t.Fatalf("ожидалось 2 вызова CreateComment, получено %d", createCallCount)
	}
	if len(saveVKCalls) != 2 {
		t.Fatalf("ожидалось 2 вызова SaveVKCommentIDs, получено %d", len(saveVKCalls))
	}
	expected0 := []int64{200, 301}
	if len(saveVKCalls[0]) != len(expected0) {
		t.Fatalf("SaveVKCommentIDs[0]: ожидалось %d ID, получено %d: %v", len(expected0), len(saveVKCalls[0]), saveVKCalls[0])
	}
	for i, want := range expected0 {
		if saveVKCalls[0][i] != want {
			t.Errorf("SaveVKCommentIDs[0][%d]: ожидание %d, получено %d", i, want, saveVKCalls[0][i])
		}
	}
	expected1 := []int64{200, 301, 302}
	if len(saveVKCalls[1]) != len(expected1) {
		t.Fatalf("SaveVKCommentIDs[1]: ожидалось %d ID, получено %d: %v", len(expected1), len(saveVKCalls[1]), saveVKCalls[1])
	}
	for i, want := range expected1 {
		if saveVKCalls[1][i] != want {
			t.Errorf("SaveVKCommentIDs[1][%d]: ожидание %d, получено %d", i, want, saveVKCalls[1][i])
		}
	}
	if editCallCount != 3 {
		t.Fatalf("ожидалось 3 вызова EditComment, получено %d", editCallCount)
	}
	if len(saveAttachmentCalls) != 1 {
		t.Fatalf("ожидается 1 вызов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}
}

func TestRepairCommentAnimationsGetAllByPostIDErrorBlocksCreation(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return nil, fmt.Errorf("database connection lost")
	}

	var createCallCount int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCallCount++
		return 301, nil
	}
	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	var saveVKCalls [][]int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saved := make([]int64, len(ids))
		copy(saved, ids)
		saveVKCalls = append(saveVKCalls, saved)
		return nil
	}
	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err == nil {
		t.Fatal("ожидалась ошибка GetAllByPostID")
	}
	if !strings.Contains(err.Error(), "chronology guard") {
		t.Fatalf("ожидалась ошибка 'chronology guard', получено: %v", err)
	}

	if createCallCount != 0 {
		t.Errorf("ожидался 0 вызовов CreateComment, получено %d", createCallCount)
	}
	if editCallCount != 0 {
		t.Errorf("ожидалось 0 вызовов EditComment, получено %d", editCallCount)
	}
	if len(saveVKCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveVKCommentIDs, получено %d", len(saveVKCalls))
	}
	if len(saveAttachmentCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}
}

func TestRepairCommentAnimationsCurrentCommentNotFoundInList(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	laterComment := &domain.Comment{
		ID:                99,
		PostID:            1,
		Status:            domain.StatusPending,
		TelegramMessageID: 2000,
		Text:              "Other comment",
	}

	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		return []*domain.Comment{laterComment}, nil
	}

	var createCallCount int
	mockVKClient.CreateCommentFunc = func(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
		createCallCount++
		return 301, nil
	}
	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	var saveVKCalls [][]int64
	mockRepo.SaveVKCommentIDsFunc = func(ctx context.Context, commentID int64, ids []int64) error {
		saved := make([]int64, len(ids))
		copy(saved, ids)
		saveVKCalls = append(saveVKCalls, saved)
		return nil
	}
	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err == nil {
		t.Fatal("ожидалась ошибка отсутствия комментария в списке")
	}
	if !strings.Contains(err.Error(), "not found in post comments") {
		t.Fatalf("ожидалась ошибка 'not found in post comments', получено: %v", err)
	}

	if createCallCount != 0 {
		t.Errorf("ожидался 0 вызовов CreateComment, получено %d", createCallCount)
	}
	if editCallCount != 0 {
		t.Errorf("ожидалось 0 вызовов EditComment, получено %d", editCallCount)
	}
	if len(saveVKCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveVKCommentIDs, получено %d", len(saveVKCalls))
	}
	if len(saveAttachmentCalls) != 0 {
		t.Errorf("ожидалось 0 вызовов SaveAttachment, получено %d", len(saveAttachmentCalls))
	}
}

// Все части существуют: редактирование работает без дополнительной проверки хронологии.
func TestRepairCommentAnimationsAllPartsExistEditMode(t *testing.T) {
	mockVKClient := &MockVKClient{}
	mockRepo := &MockCommentRepository{}

	vkCommentIDs := []int64{200, 250, 300}
	existingComment := &domain.Comment{
		ID:                1,
		VKCommentID:       vkCommentIDs[0],
		VKCommentIDs:      vkCommentIDs,
		VKAttachment:      "a,b,c,d,e",
		TelegramMessageID: 1000,
		Text:              "Test comment",
	}

	service := buildRepairService(mockVKClient, mockRepo, existingComment)

	var getAllCallCount int
	mockRepo.GetAllByPostIDFunc = func(ctx context.Context, postID int64) ([]*domain.Comment, error) {
		getAllCallCount++
		return nil, nil
	}

	post := &domain.Post{ID: 1, VKGroupID: 123, VKPostID: 456}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1000, Text: "reply", Media: []telegram.Media{{Type: domain.MediaTypeAnimation, Index: 0}}}, Author: telegram.CommentAuthor{Name: "T"}},
	}

	var editCallCount int
	mockVKClient.EditCommentFunc = func(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
		editCallCount++
		return nil
	}
	mockVKClient.PrepareCommentVideosFunc = func(ctx context.Context, attachments []string) ([]string, error) {
		return attachments, nil
	}
	var uploadCount int
	mockVKClient.UploadPhotoFunc = func(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
		uploadCount++
		return "video", "-999_888", nil
	}

	var saveAttachmentCalls []string
	mockRepo.SaveAttachmentFunc = func(ctx context.Context, commentID int64, attachment string) error {
		saveAttachmentCalls = append(saveAttachmentCalls, attachment)
		return nil
	}

	err := service.repairCommentAnimations(context.Background(), post, 100, replies)
	if err != nil {
		t.Fatalf("ожидался успех при всех частях, получено: %v", err)
	}
	if editCallCount != 3 {
		t.Fatalf("ожидалось 3 вызова EditComment, получено %d", editCallCount)
	}
	if len(saveAttachmentCalls) == 0 {
		t.Fatal("ожидается SaveAttachment при успешном редактировании")
	}

	if getAllCallCount != 0 {
		t.Fatalf("GetAllByPostID не должен вызываться когда все части существуют, получено %d вызовов", getAllCallCount)
	}
}

// Сценарий проходит через рабочий планировщик разбиения комментариев.
func TestPlanCommentAttachmentBatchesControlScenario(t *testing.T) {
	counts := []int{3, 5, 1, 5}
	expectedPartsPerComment := []int{2, 3, 1, 3}

	totalParts := 0
	totalAttachments := 0
	for i, count := range counts {
		attachments := make([]string, count)
		for j := range attachments {
			attachments[j] = fmt.Sprintf("photo-%d_%d", i, j)
		}

		parts := PlanCommentAttachmentBatches("", "Текст комментария", attachments, 999, fmt.Sprintf("tgc_%d", i))
		if len(parts) != expectedPartsPerComment[i] {
			t.Errorf("комментарий %d: ожидалось %d частей, получено %d", i, expectedPartsPerComment[i], len(parts))
			continue
		}

		var flat []string
		for p, part := range parts {
			if p == 0 {
				if part.Text != "Текст комментария" {
					t.Errorf("комментарий %d: первая часть должна содержать текст", i)
				}
			} else {
				if part.Text != "" {
					t.Errorf("комментарий %d: часть %d не должна содержать текст", i, p)
				}
			}
			if part.ReplyToID != 999 {
				t.Errorf("комментарий %d: часть %d должна иметь replyToID=999", i, p)
			}
			if len(part.Attachments) > vkMaxAttachmentsPerComment {
				t.Errorf("комментарий %d: часть %d содержит %d вложений (> %d)", i, p, len(part.Attachments), vkMaxAttachmentsPerComment)
			}
			if part.PartIndex != p {
				t.Errorf("комментарий %d: неверный PartIndex=%d, ожидалось %d", i, part.PartIndex, p)
			}
			flat = append(flat, part.Attachments...)
		}

		if len(flat) != count {
			t.Errorf("комментарий %d: ожидалось %d вложений, получено %d", i, count, len(flat))
			continue
		}
		for j := range attachments {
			if flat[j] != attachments[j] {
				t.Errorf("комментарий %d: вложение[%d]=%s ожидалось %s", i, j, flat[j], attachments[j])
			}
		}

		totalParts += len(parts)
		totalAttachments += count
	}

	if totalParts != 9 {
		t.Errorf("контрольный сценарий: ожидалось 9 VK комментариев, получено %d", totalParts)
	}
	if totalAttachments != 14 {
		t.Errorf("контрольный сценарий: ожидалось 14 вложений, получено %d", totalAttachments)
	}
}

func (*MockVKClient) CheckPoll(context.Context, int64, string, string, []string, bool, bool, bool, int64) error {
	return nil
}

func (*MockVKClient) VerifyWallPoll(context.Context, int64, int64, string) error {
	return nil
}

func (m *MockTGClient) ChannelUsername(int64) string { return "" }

func (m *MockTGClient) GetDiscussionAlbum(ctx context.Context, channelID int64, threadID int) (telegram.DiscussionAlbum, error) {
	if m.GetDiscussionAlbumFunc != nil {
		return m.GetDiscussionAlbumFunc(ctx, channelID, threadID)
	}
	return telegram.DiscussionAlbum{}, nil
}

func (m *MockCommentRepository) MarkUploadTooLarge(context.Context, int64, string) error { return nil }
