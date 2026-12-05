package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

const audioCaption = "Listen here: https://song.link/track"

type audioCaptionMediaRepo struct {
	mediaRepository
	media []*domain.Media
}

func (r audioCaptionMediaRepo) GetByPostID(context.Context, int64) ([]*domain.Media, error) {
	return r.media, nil
}

func TestPublishPostAudioCaption(t *testing.T) {
	voice := audioFixture(t, "-c:a", "libopus", "-f", "ogg", "pipe:1")
	music := audioFixture(t, "-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1")
	for _, tc := range []struct {
		name, wantText, wantMedia string
		media                     []string
		file                      *telegram.DownloadedFile
	}{
		{"voice", "", "video-9_42", []string{domain.MediaTypeAudio}, &telegram.DownloadedFile{
			Type: domain.MediaTypeAudio, Data: voice, FileName: "voice.ogg", Audio: telegram.AudioMetadata{Voice: true},
		}},
		{"music", "", "video-9_42", []string{domain.MediaTypeAudio}, &telegram.DownloadedFile{
			Type: domain.MediaTypeAudio, Data: music, FileName: "track.m4a",
			Audio: telegram.AudioMetadata{Title: "Track", Performer: "Artist", DurationSeconds: 1},
		}},
		{"audio album", "", "video-9_42,video-9_42", []string{domain.MediaTypeAudio, domain.MediaTypeAudio}, nil},
		{"audio and video", audioCaption, "video-9_42,video-9_42", []string{domain.MediaTypeAudio, domain.MediaTypeVideo}, nil},
		{"video and audio", audioCaption, "video-9_42,video-9_42", []string{domain.MediaTypeVideo, domain.MediaTypeAudio}, nil},
		{"video", audioCaption, "video-9_42", []string{domain.MediaTypeVideo}, nil},
		{"text only", audioCaption, "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sql.OpenDB(roundPostConnector{conn: &roundPostSQL{t: t, guid: "saved-guid"}})
			defer db.Close()
			media := make([]*domain.Media, 0, len(tc.media))
			for _, kind := range tc.media {
				media = append(media, &domain.Media{TelegramFileType: kind, Status: domain.StatusCompleted,
					VKAttachmentType: "video", VKAttachmentID: "-9_42"})
			}
			var repo mediaRepository = audioCaptionMediaRepo{media: media}
			var tg TelegramDownloader
			if tc.file != nil {
				repo = &postMediaState{media: domain.Media{ID: 1, TelegramMessageID: 10, TelegramFileType: domain.MediaTypeAudio}}
				tg = &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
					return tc.file, nil
				}}
			}
			count, uploads := 0, 0
			client := &MockVKClient{
				UploadVideoFunc: func(_ context.Context, groupID int64, data []byte, name string) (string, string, error) {
					uploads++
					if tc.file == nil || groupID != 9 || name != mediaFileName(tc.file.FileName, ".mp4") || http.DetectContentType(data) != "video/mp4" {
						t.Errorf("wrong audio upload: group=%d file=%s type=%s", groupID, name, http.DetectContentType(data))
					}
					return "video", "-9_42", nil
				},
				CreatePostFunc: func(_ context.Context, groupID int64, text string, attachments []string, guid string, _ bool) (int64, error) {
					count++
					if groupID != 9 || text != tc.wantText || guid != "saved-guid" ||
						strings.Join(attachments, ",") != tc.wantMedia {
						t.Errorf("VK post: group=%d text=%q attachments=%v guid=%q", groupID, text, attachments, guid)
					}
					return 409, nil
				},
			}
			svc := &MigrationService{tgClient: tg, mediaRepo: repo, postRepo: repository.NewPostRepository(db), vkClient: client,
				cfg: &config.Config{}, log: nopLogger{}}
			id, edit, err := svc.publishPost(t.Context(), &domain.Post{ID: 1, VKGroupID: 9, Text: audioCaption, MediaCount: len(media)})
			if err != nil || id != 409 || edit != nil || count != 1 || (tc.file != nil && uploads != 1) || (tc.file == nil && uploads != 0) {
				t.Fatalf("publish = %d, %+v, %v, calls=%d, uploads=%d", id, edit, err, count, uploads)
			}
		})
	}
}

func TestMigrateAudioCommentCaptionsPreserveAuthorsAndReplies(t *testing.T) {
	author := telegram.CommentAuthor{Name: "Alex", Username: "alex"}
	audio := telegram.Media{Type: domain.MediaTypeAudio}
	video := telegram.Media{Type: domain.MediaTypeVideo}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 10, Text: "Voice caption", Media: []telegram.Media{audio}}, ChannelTitle: "Channel"},
		{Message: telegram.Message{MessageID: 11, Text: audioCaption, Media: []telegram.Media{audio}}, ChannelTitle: "Channel"},
		{Message: telegram.Message{MessageID: 12, Text: "Voice caption", Media: []telegram.Media{audio}}, Author: author},
		{Message: telegram.Message{MessageID: 13, Text: audioCaption, Media: []telegram.Media{audio}}, Author: author, ReplyToID: 11},
		{Message: telegram.Message{MessageID: 14, Text: audioCaption, Media: []telegram.Media{audio}}, ReplyToID: 13},
		{Message: telegram.Message{MessageID: 15, Text: "Voice caption", Media: []telegram.Media{audio}}, Author: author, ReplyToID: 10},
		{Message: telegram.Message{MessageID: 16, Text: audioCaption, GroupedID: 24, Media: []telegram.Media{audio}}, Author: author},
		{Message: telegram.Message{MessageID: 17, Text: "Video caption", GroupedID: 24, Media: []telegram.Media{video}}, Author: author},
		{Message: telegram.Message{MessageID: 18, Text: audioCaption}},
		{Message: telegram.Message{MessageID: 19, Text: audioCaption, GroupedID: 25, Media: []telegram.Media{audio}}, Author: author},
		{Message: telegram.Message{MessageID: 20, Text: "Track two", GroupedID: 25, Media: []telegram.Media{audio}}, Author: author},
		{Message: telegram.Message{MessageID: 21, Text: "Track three", GroupedID: 25, Media: []telegram.Media{audio}}, Author: author},
	}
	got := migrateFormattedComments(t, replies)
	want := []commentCall{
		{reply: 0, text: "", media: "video-9_10"},
		{reply: 0, text: "", media: "video-9_11"},
		{reply: 0, text: "Alex (@alex)", media: "video-9_12"},
		{reply: 502, text: "Alex (@alex) → Channel", media: "video-9_13"},
		{reply: 504, text: "→ Alex (@alex)", media: "video-9_14"},
		{reply: 501, text: "Alex (@alex) → Channel", media: "video-9_15"},
		{reply: 0, text: "Alex (@alex)\n" + audioCaption + "\n\nVideo caption", media: "video-9_16,video-9_17"},
		{reply: 0, text: audioCaption},
		{reply: 0, text: "Alex (@alex)", media: "video-9_19,video-9_20"},
		{reply: 0, text: "Alex (@alex)", media: "video-9_21"},
	}
	for i := range got {
		got[i].guid = ""
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestMigratePreviouslyImportedAudioCommentKeepsCaptionPolicyOnRetry(t *testing.T) {
	legacy := &domain.Comment{ID: 2, TelegramMessageID: 10, TelegramMediaThreadID: 15,
		VKAttachment: "video-9_42_key", Text: audioCaption, TelegramHeader: "Alex (@alex)"}
	published := &domain.Comment{ID: 1, TelegramMessageID: 9, TelegramMediaThreadID: 15,
		VKAttachment: "video-9_43_key", Text: audioCaption, VKCommentID: 401, Status: domain.StatusCompleted}
	repo := publicationRepo(t, []*domain.Comment{published, legacy})
	sourceReads, writes := 0, 0
	readFailed := false
	repo.SaveAudioOnlyFunc = func(_ context.Context, id int64, audioOnly bool) error {
		if id != legacy.ID || !audioOnly {
			t.Fatalf("invalid classification for comment %d: %v", id, audioOnly)
		}
		legacy.TelegramAudioOnly = &audioOnly
		return nil
	}
	tg := &MockTGClient{
		GetCommentsFunc: func(_ context.Context, channelID int64, threadID int) ([]telegram.Comment, error) {
			sourceReads++
			if channelID != -123 || threadID != 15 {
				t.Fatalf("wrong source %d/%d", channelID, threadID)
			}
			return []telegram.Comment{{Message: telegram.Message{MessageID: 10, Media: []telegram.Media{{Type: domain.MediaTypeAudio}}}}}, nil
		},
	}
	client := &MockVKClient{
		CreateCommentFunc: func(_ context.Context, _, _, _ int64, text, _ string, attachments ...string) (int64, error) {
			writes++
			if text != "Alex (@alex)" || !slices.Equal(attachments, []string{"video-9_42_key"}) || legacy.TelegramAudioOnly == nil {
				t.Fatalf("comment text=%q attachments=%v classification=%v", text, attachments, legacy.TelegramAudioOnly)
			}
			return 402, nil
		},
		EditCommentFunc: func(context.Context, int64, int64, string, ...string) error {
			t.Fatal("caption filtering edited an existing VK comment")
			return nil
		},
		VerifyCommentFunc: func(context.Context, int64, int64, int64, ...string) error {
			if len(legacy.VKCommentIDs) != 1 || legacy.VKCommentIDs[0] != 402 {
				t.Fatal("verification began before the VK comment ID was saved")
			}
			if !readFailed {
				readFailed = true
				return errors.New("temporary read failure")
			}
			return nil
		},
	}
	run := func() error {
		svc := &MigrationService{commentRepo: repo, vkClient: client, tgClient: tg, cfg: &config.Config{}, log: nopLogger{}}
		return svc.migrateComments(t.Context(), &domain.Post{ID: 1, VKGroupID: 9, TelegramChannelID: -123}, 409, false, true)
	}
	if err := run(); err == nil || legacy.Status == domain.StatusCompleted {
		t.Fatalf("first run: %v, comment status=%s", err, legacy.Status)
	}
	if err := run(); err != nil || legacy.Status != domain.StatusCompleted || sourceReads != 1 || writes != 1 ||
		legacy.Text != audioCaption || published.VKCommentID != 401 {
		t.Fatalf("retry: %v, state=%+v, reads=%d, writes=%d", err, legacy, sourceReads, writes)
	}
}
