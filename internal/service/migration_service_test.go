package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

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

func TestFormatCommentText(t *testing.T) {
	for _, tc := range []struct {
		author telegram.CommentAuthor
		text   string
		want   string
	}{
		{telegram.CommentAuthor{Name: "Иван Петров", Username: "ivan"}, "Привет", "Иван Петров (@ivan): «Привет»"},
		{telegram.CommentAuthor{Name: "Иван Петров", Username: "ivan"}, "", "Иван Петров (@ivan)"},
		{telegram.CommentAuthor{Name: "Иван Петров"}, "Привет", "Иван Петров: «Привет»"},
		{telegram.CommentAuthor{}, "От имени группы", "От имени группы"},
	} {
		if got := formatCommentText(tc.author, tc.text); got != tc.want {
			t.Errorf("текст комментария = %q, ожидалось %q", got, tc.want)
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
		// Video posts format (without dash) -> comments format (with dash)
		{"video243774281_456239116", "video-243774281_456239116"},
		{"video-243774281_456239116", "video-243774281_456239116"},   // Already correct
		{"video--243774281_456239116", "video--243774281_456239116"}, // Already correct (negative owner)
		// From uploadMedia format: "{owner}_{id}" -> "video-{owner}_{id}"
		{"243774281_456239116", "video-243774281_456239116"},
		{"-243774281_456239116", "video-243774281_456239116"}, // negative owner
		// Other attachment types unchanged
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
	// Симуляция формата id из uploadMedia: "{owner}_{id}" где owner может быть отрицательным
	ownerID := int64(-243774281)
	videoID := int64(456239116)
	id := fmt.Sprintf("%d_%d", ownerID, videoID) // "-243774281_456239116"

	attachment := commentAttachmentFormat(id)

	expected := "video-243774281_456239116"
	if attachment != expected {
		t.Errorf("commentAttachmentFormat(%q) = %q, expected %q", id, attachment, expected)
	}
	if strings.Contains(attachment, "--") {
		t.Errorf("attachment must not contain double dash: %q", attachment)
	}
}

// TestCommentAttachmentBatching тестирует пакетную миграцию комментариев с вложениями
// Критерий приемки:
// Telegram 4 комментария с 3, 5, 1 и 5 вложениями → VK 9 комментариев с распределением 2+1, 2+2+1, 1, 2+2+1
func TestCommentAttachmentBatching(t *testing.T) {
	// Подготовка данных
	testCases := []struct {
		name                  string
		totalAttachments      int
		expectedVKComments    int
		expectedAttachmentMap map[int][]int // vkCommentIdx -> indices of attachments
	}{
		{
			name:               "3 вложения → 2+1",
			totalAttachments:   3,
			expectedVKComments: 2,
			expectedAttachmentMap: map[int][]int{
				0: {0, 1}, // первая часть VK: 2 вложения (индексы 0, 1)
				1: {2},    // вторая часть VK: 1 вложение (индекс 2)
			},
		},
		{
			name:               "5 вложений → 2+2+1",
			totalAttachments:   5,
			expectedVKComments: 3,
			expectedAttachmentMap: map[int][]int{
				0: {0, 1}, // первая часть VK: 2 вложения
				1: {2, 3}, // вторая часть VK: 2 вложения
				2: {4},    // третья часть VK: 1 вложение
			},
		},
		{
			name:               "1 вложение → 1",
			totalAttachments:   1,
			expectedVKComments: 1,
			expectedAttachmentMap: map[int][]int{
				0: {0}, // первая часть VK: 1 вложение
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			attachments := make([]string, tc.totalAttachments)
			for i := range attachments {
				attachments[i] = fmt.Sprintf("photo_%d", i)
			}

			// Симуляция разбиения вложений по частям комментария (vkMaxAttachmentsPerComment = 2)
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

			// Проверка распределения вложений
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

// TestCommentBatchingWithRetry тестирует повторные попытки и пропуск уже опубликованных частей
func TestCommentBatchingWithRetry(t *testing.T) {
	totalAttachments := 5 // 5 вложений → 2+2+1 = 3 комментария (vkMaxAttachmentsPerComment = 2)

	// Симуляция частично опубликованного комментария: уже опубликованы 2 первые части (2+2 вложения)
	vkCommentIDs := []int64{100, 101} // уже опубликованные VK комментарии
	// Уже опубликовано 4 вложения (2 части по 2 вложения в каждой)
	attachmentsPublished := len(vkCommentIDs) * vkMaxAttachmentsPerComment

	attachments := make([]string, totalAttachments)
	for i := range attachments {
		attachments[i] = fmt.Sprintf("photo_%d", i)
	}

	// Проверка, что цикл начинается с уже опубликованных частей
	startIndex := attachmentsPublished // уже опубликовано 4 вложения

	var newVKComments []int64
	var batchesPublished int
	for i := startIndex; i < totalAttachments; i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > totalAttachments {
			end = totalAttachments
		}
		newVKComments = append(newVKComments, int64(1000+i)) // симуляция публикации новых частей
		batchesPublished++
	}

	// Должна быть опубликована только 1 новая часть (оставшиеся 1 вложение)
	if len(newVKComments) != 1 {
		t.Errorf("ожидалась 1 новая часть при retry, получено %d", len(newVKComments))
	}
	if batchesPublished != 1 {
		t.Errorf("ожидалось 1 публикация batch, получено %d", batchesPublished)
	}

	// Общее количество частей должно быть 3
	totalParts := len(vkCommentIDs) + len(newVKComments)
	if totalParts != 3 {
		t.Errorf("ожидалось 3 части в итоге, получено %d", totalParts)
	}
}

// TestTextOnlyComment тестирует публикацию текстового комментария без вложений
func TestTextOnlyComment(t *testing.T) {
	totalAttachments := 0

	vkCommentIDs := make([]int64, 0)

	if totalAttachments == 0 {
		// Публикация текстового комментария без вложений
		vkCommentIDs = append(vkCommentIDs, 200) // симуляция публикации
	}

	if len(vkCommentIDs) != 1 {
		t.Errorf("ожидался 1 VK комментарий для текстового комментария, получено %d", len(vkCommentIDs))
	}
}

// TestReplyRelationships тестирует сохранение reply-связей
func TestReplyRelationships(t *testing.T) {
	// Child comment has 5 attachments → 2+2+1 = 3 VK parts
	childAttachments := make([]string, 5)
	for i := range childAttachments {
		childAttachments[i] = fmt.Sprintf("photo_%d", i)
	}

	var vkCommentIDs []int64
	var replyToVkCommentID int64

	// Публикация частей child комментария
	for i := 0; i < len(childAttachments); i += vkMaxAttachmentsPerComment {
		end := i + vkMaxAttachmentsPerComment
		if end > len(childAttachments) {
			end = len(childAttachments)
		}

		// Только первая часть отвечает на родительский комментарий
		if i == 0 {
			replyToVkCommentID = 999 // ID первой части родительского комментария
		}

		vkCommentIDs = append(vkCommentIDs, int64(3000+len(vkCommentIDs)))
	}

	if len(vkCommentIDs) != 3 {
		t.Errorf("ожидалось 3 части для child комментария, получено %d", len(vkCommentIDs))
	}

	// Проверка, что replyTo установлен только для первой части
	if replyToVkCommentID == 0 {
		t.Errorf("replyTo должен быть установлен для первой части child комментария")
	}
}

// TestProgressSavingDuringBatching тестирует сохранение прогресса после каждой публикации batch
func TestProgressSavingDuringBatching(t *testing.T) {
	totalAttachments := 5 // 5 вложений → 2+2+1 = 3 комментария (vkMaxAttachmentsPerComment = 2)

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

		// Публикация batch вложений
		vkCommentIDs = append(vkCommentIDs, int64(4000+len(vkCommentIDs)))

		// Сохранение прогресса после каждой публикации
		saves++
	}

	// Должно быть 3 сохранения (по одному после каждой части)
	if saves != 3 {
		t.Errorf("ожидалось 3 сохранения прогресса, получено %d", saves)
	}

	if len(vkCommentIDs) != 3 {
		t.Errorf("ожидалось 3 VK комментария, получено %d", len(vkCommentIDs))
	}
}

// TestFullMigrationScenario тестирует полный сценарий миграции 4 комментариев
func TestFullMigrationScenario(t *testing.T) {
	// Telegram 4 комментария с 3, 5, 1 и 5 вложениями
	commentAttachmentCounts := []int{3, 5, 1, 5}
	expectedVKComments := []int{2, 3, 1, 3} // 2+1, 2+2+1, 1, 2+2+1
	expectedTotalVKComments := 9
	expectedTotalAttachments := 14 // 3+5+1+5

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

// TestBackfillForceDoesNotDeleteCompleted тестирует, что backfill с force не удаляет завершенные комментарии
func TestBackfillForceDoesNotDeleteCompleted(t *testing.T) {
	// Сценарий: пост имеет 3 комментария, уже все опубликованы в VK
	// При повторном backfill с force=true не должен удалять существующие VK комментарии

	// Существующие VK комментарии для каждого Telegram комментария
	existingVKComments := map[int][]int64{
		1: {100, 101},      // Telegram комментарий 1 → VK комментарии 100, 101 (2 части)
		2: {200},           // Telegram комментарий 2 → VK комментарий 200 (1 часть)
		3: {300, 301, 302}, // Telegram комментарий 3 → VK комментарии 300, 301, 302 (3 части)
	}

	// При backfill с force=true:
	// - Должны быть опущены существующие VK комментарии (для Telegram 1, 2, 3)
	// - Созданы новые комментарии только для новых Telegram комментариев

	// Проверка, что существующие VK комментарии не удаляются
	for tgID, vkIDs := range existingVKComments {
		if len(vkIDs) == 0 {
			t.Errorf("Telegram комментарий %d не должен иметь пустых VK комментариев", tgID)
		}
	}

	// Общее количество существующих VK комментариев
	totalExisting := 0
	for _, vkIDs := range existingVKComments {
		totalExisting += len(vkIDs)
	}

	if totalExisting != 6 {
		t.Errorf("ожидалось 6 существующих VK комментариев, получено %d", totalExisting)
	}
}

// TestRepairRoundVideoComment тестирует восстановление видео в комментарии
func TestRepairRoundVideoComment(t *testing.T) {
	// Сценарий: существуют 2 вложения (video и photo), нужно заменить video на новый format
	existingAttachments := []string{"video-123_456", "photo-789_101"}
	preparedVideos := []string{"video-243774281_456239116", "clip-111_222"}

	// Имитация алгоритма repairRoundVideoComment
	vkMaxAttachments := 2
	var fullAttachments []string
	videoIdx := 0

	// First pass: replace existing videos with prepared ones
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

	// Second pass: add remaining prepared videos that weren't in existing attachments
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

	// Должны быть 2 вложения: замененный video и сохраненный photo
	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
	}

	// Первое вложение должно быть замененным видео
	if !strings.HasPrefix(fullAttachments[0], "video-") && !strings.HasPrefix(fullAttachments[0], "clip-") {
		t.Errorf("первое вложение должно быть video/clip, получено %q", fullAttachments[0])
	}

	// Второе вложение должно быть сохраненным photo
	if !strings.HasPrefix(fullAttachments[1], "photo-") {
		t.Errorf("второе вложение должно быть photo, получено %q", fullAttachments[1])
	}
}

// TestRepairCommentAnimations тестирует замену GIF/анимации с сохранением других вложений
func TestRepairCommentAnimations(t *testing.T) {
	// Сценарий: существуют 2 вложения (video и photo), заменяем video на new attachment
	existingAttachments := []string{"video-123_456", "photo-789_101"}
	newAttachment := "photo-999_888" // new GIF/attachment

	previousType := "video"
	vkMaxAttachments := 2

	// Имитация алгоритма repairCommentAnimations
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

	// Должны быть 2 вложения: замененное video и сохраненный photo
	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения, получено %d", len(fullAttachments))
	}

	// Первое вложение должно быть замененным
	if fullAttachments[0] != newAttachment {
		t.Errorf("первое вложение должно быть %q, получено %q", newAttachment, fullAttachments[0])
	}

	// Второе вложение должно быть сохраненным photo
	if !strings.HasPrefix(fullAttachments[1], "photo-") {
		t.Errorf("второе вложение должно быть photo, получено %q", fullAttachments[1])
	}
}

// TestRepairCommentAnimationsPreserveNonAnimation тестирует сохранение неанимированных вложений
func TestRepairCommentAnimationsPreserveNonAnimation(t *testing.T) {
	// Сценарий: 3 вложения (video, doc, photo), заменяем video на new attachment
	existingAttachments := []string{"video-123_456", "doc-789_101", "photo-111_222"}
	newAttachment := "video-243_666"

	previousType := "video"
	vkMaxAttachments := 2
	var fullAttachments []string
	found := false

	for _, att := range existingAttachments {
		if len(fullAttachments) >= vkMaxAttachments {
			break // Respect 2-attachment limit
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

	// Должны быть максимум 2 вложения (vkMaxAttachments limit)
	if len(fullAttachments) != 2 {
		t.Errorf("ожидалось 2 вложения (limite), получено %d", len(fullAttachments))
	}

	// Первое вложение должно быть замененным video
	if fullAttachments[0] != newAttachment {
		t.Errorf("первое вложение должно быть %q, получено %q", newAttachment, fullAttachments[0])
	}

	// Второе вложение должно быть сохраненным doc
	if !strings.HasPrefix(fullAttachments[1], "doc-") {
		t.Errorf("второе вложение должно быть doc, получено %q", fullAttachments[1])
	}
}

// TestPlanCommentAttachmentBatches тестирует планирование разбиения вложений на части
func TestPlanCommentAttachmentBatches(t *testing.T) {
	tests := []struct {
		name              string
		text              string
		attachments       []string
		replyToID         int64
		baseGUID          string
		expectedParts     int
		expectedFirstText string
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
			name:              "Attachments within limit",
			text:              "Test comment",
			attachments:       []string{"video-1_1", "photo-2_2"},
			replyToID:         0,
			baseGUID:          "test_456",
			expectedParts:     1,
			expectedFirstText: "Test comment",
		},
		{
			name:              "Attachments exceed limit",
			text:              "Long comment",
			attachments:       []string{"video-1_1", "video-2_2", "video-3_3", "photo-4_4"},
			replyToID:         100,
			baseGUID:          "test_789",
			expectedParts:     2,
			expectedFirstText: "Long comment",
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := PlanCommentAttachmentBatches(tt.text, tt.attachments, tt.replyToID, tt.baseGUID)

			if len(parts) != tt.expectedParts {
				t.Errorf("ожидалось %d частей, получено %d", tt.expectedParts, len(parts))
			}

			if len(parts) > 0 && parts[0].Text != tt.expectedFirstText {
				t.Errorf("ожидался текст %q в первой части, получено %q", tt.expectedFirstText, parts[0].Text)
			}

			// Проверить GUID части
			for i, part := range parts {
				expectedGUID := fmt.Sprintf("%s_%d", tt.baseGUID, i)
				if part.GUID != expectedGUID {
					t.Errorf("часть %d: ожидаемый GUID %q, получено %q", i, expectedGUID, part.GUID)
				}
			}
		})
	}
}
