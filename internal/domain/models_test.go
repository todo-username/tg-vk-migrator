package domain

import (
	"testing"
	"time"
)

func TestPostConstants(t *testing.T) {
	if StatusPending != "pending" {
		t.Errorf("Expected StatusPending to be 'pending', got '%s'", StatusPending)
	}
	if StatusProcessing != "processing" {
		t.Errorf("Expected StatusProcessing to be 'processing', got '%s'", StatusProcessing)
	}
	if StatusCompleted != "completed" {
		t.Errorf("Expected StatusCompleted to be 'completed', got '%s'", StatusCompleted)
	}
	if StatusFailed != "failed" {
		t.Errorf("Expected StatusFailed to be 'failed', got '%s'", StatusFailed)
	}
}

func TestMediaTypeConstants(t *testing.T) {
	if MediaTypePhoto != "photo" {
		t.Errorf("Expected MediaTypePhoto to be 'photo', got '%s'", MediaTypePhoto)
	}
	if MediaTypeVideo != "video" {
		t.Errorf("Expected MediaTypeVideo to be 'video', got '%s'", MediaTypeVideo)
	}
	if MediaTypeDocument != "document" {
		t.Errorf("Expected MediaTypeDocument to be 'document', got '%s'", MediaTypeDocument)
	}
	if MediaTypeAudio != "audio" {
		t.Errorf("Expected MediaTypeAudio to be 'audio', got '%s'", MediaTypeAudio)
	}
}

func TestPostCreation(t *testing.T) {
	now := time.Now()
	post := Post{
		ID:                1,
		TelegramChannelID: -1001234567890,
		TelegramMessageID: 100,
		VKGroupID:         123456789,
		Text:              "Test post",
		MediaType:         MediaTypePhoto,
		MediaCount:        1,
		HasPoll:           false,
		CreatedAt:         now,
		Status:            StatusPending,
		RetryCount:        0,
	}

	if post.ID != 1 {
		t.Errorf("Expected ID to be 1, got %d", post.ID)
	}
	if post.Status != StatusPending {
		t.Errorf("Expected Status to be 'pending', got '%s'", post.Status)
	}
}

func TestMediaCreation(t *testing.T) {
	media := Media{
		ID:               1,
		PostID:           1,
		TelegramFileID:   "test_file_id",
		TelegramFileType: MediaTypePhoto,
		Status:           StatusPending,
		RetryCount:       0,
	}

	if media.TelegramFileType != MediaTypePhoto {
		t.Errorf("Expected TelegramFileType to be 'photo', got '%s'", media.TelegramFileType)
	}
}

func TestCommentCreation(t *testing.T) {
	now := time.Now()
	comment := Comment{
		ID:                1,
		PostID:            1,
		TelegramMessageID: 200,
		Text:              "Test comment",
		CreatedAt:         now,
		Status:            StatusPending,
		RetryCount:        0,
	}

	if comment.PostID != 1 {
		t.Errorf("Expected PostID to be 1, got %d", comment.PostID)
	}
}

func TestPollCreation(t *testing.T) {
	poll := Poll{
		Question:      "Test question?",
		Options:       []string{"Option 1", "Option 2"},
		AllowMultiple: false,
		Anonymous:     true,
	}

	if len(poll.Options) != 2 {
		t.Errorf("Expected 2 options, got %d", len(poll.Options))
	}
	if !poll.Anonymous {
		t.Error("Expected poll to be anonymous")
	}
}
