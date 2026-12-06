package domain

import "time"

type ChannelMapping struct {
	TelegramChannelID int64
	VKGroupID         int64
}

// TelegramMessageRef identifies a message in a channel or supergroup.
type TelegramMessageRef struct {
	ChannelID int64 `json:"channel_id"`
	MessageID int   `json:"message_id"`
}

type Post struct {
	ID                int64
	TelegramChannelID int64
	TelegramMessageID int   // ID первого сообщения (для альбома — минимальный ID в группе)
	GroupedID         int64 // ID альбома в Telegram (0, если пост не альбом)
	Carousel          bool
	VKGroupID         int64
	VKPostID          int64
	VKPollAttachment  string
	Text              string
	MediaType         string
	MediaCount        int
	HasPoll           bool
	ReplyTargets      []TelegramMessageRef
	PreviewURL        string
	Poll              *Poll
	CreatedAt         time.Time
	Status            string // pending, processing, completed, failed, skipped
	ErrorMessage      string
	RetryCount        int
	RetryAfter        *time.Time
}

type Media struct {
	ID                 int64
	PostID             int64
	TelegramFileID     string // ключ "<channel_id>:<message_id>": файл скачивается заново по сообщению
	TelegramMessageID  int
	TelegramMediaIndex int
	TelegramFileType   string // photo, video, document, audio
	VKAttachmentType   string
	VKAttachmentID     string
	VKUploadPending    bool
	Status             string // pending, downloading, uploading, completed, failed
	RetryCount         int
}

type Comment struct {
	ID                    int64
	PostID                int64
	TelegramMessageID     int
	TelegramReplyToID     int
	TelegramAlbumIDs      []int
	TelegramMediaThreadID int // ID поста в канале, если в комментарии есть файл
	VKAttachment          string
	VKCommentID           int64   // Первый VK comment ID (для обратной совместимости)
	VKCommentIDs          []int64 // Все VK comment IDs (для разбитых комментариев)
	VKPublicationPending  bool
	VKPublicationGUID     string
	VKRepairAttachment    string
	ReplyContext          string
	TelegramHeader        string
	TelegramAudioOnly     *bool // nil for comments imported before audio caption filtering
	Text                  string
	CreatedAt             time.Time
	Status                string
	ErrorMessage          string
	RetryCount            int
	RetryAfter            *time.Time
}

type Poll struct {
	Question         string   `json:"question"`
	Options          []string `json:"options"`
	AllowMultiple    bool     `json:"allow_multiple"`
	Anonymous        bool     `json:"anonymous"`
	RevotingDisabled bool     `json:"revoting_disabled,omitempty"`
	Quiz             bool     `json:"quiz,omitempty"`
	EndDate          int64    `json:"end_date,omitempty"`
}

const (
	StatusUploadTooLarge = "upload_too_large" // confirmed VK document rejection, before saving
	StatusPending        = "pending"
	StatusProcessing     = "processing"
	StatusCompleted      = "completed"
	StatusFailed         = "failed"
	StatusSkipped        = "skipped" // в посте нет контента, который можно перенести в VK
)

const (
	MediaTypePhoto     = "photo"
	MediaTypeVideo     = "video"
	MediaTypeDocument  = "document"
	MediaTypeAudio     = "audio"
	MediaTypeAnimation = "animation"
	MediaTypeTGS       = "tgs"
)

// PostLinkEdit carries a published message's source text and immutable attachment IDs.
type PostLinkEdit struct {
	OriginalText     string
	SentText         string
	Attachments      []string
	VideoAttachments []string // original ordered attachments while processing is pending
	Carousel         bool
}
