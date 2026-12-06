package telegram

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func TestDownloadMediaRefreshesExpiredReference(t *testing.T) {
	t.Run("refresh and download", func(t *testing.T) {
		client, counts := newReferenceTestClient(t)
		file, err := client.DownloadMedia(t.Context(), 12, 5, 0, 3)
		if err != nil || file == nil || string(file.Data) != "abc" || counts.reads != 2 || counts.downloads != 2 {
			t.Fatalf("download = %+v, reads=%d, downloads=%d, error=%v", file, counts.reads, counts.downloads, err)
		}
		want := AudioMetadata{Voice: true, DurationSeconds: 12, Title: "Title", Performer: "Artist", Source: "Channel"}
		if file.Type != "audio" || file.MimeType != "audio/ogg" || file.FileName != "recording.ogg" || file.Audio != want {
			t.Fatalf("downloaded audio metadata = %+v", file)
		}
	})
	t.Run("server sends more data than declared", func(t *testing.T) {
		client, _ := newReferenceTestClient(t)
		file, err := client.DownloadMedia(t.Context(), 12, 5, 0, 2)
		if err == nil || file != nil {
			t.Fatalf("oversized download = %+v, error=%v", file, err)
		}
	})
}

type telegramDownloadCounts struct{ reads, downloads int }

func newReferenceTestClient(t *testing.T) (*Client, *telegramDownloadCounts) {
	t.Helper()
	counts := &telegramDownloadCounts{}
	client := &Client{
		ready:      make(chan struct{}),
		log:        logger.NewLogger(),
		downloader: downloader.NewDownloader(),
		channels:   map[int64]*channelInfo{12: {title: "Channel", input: &tg.InputChannel{ChannelID: 12, AccessHash: 34}}},
		api: tg.NewClient(testInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch req := in.(type) {
			case *tg.ChannelsGetMessagesRequest:
				counts.reads++
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
					Messages: []tg.MessageClass{&tg.Message{ID: 5, Media: &tg.MessageMediaDocument{
						Document: &tg.Document{
							ID: 9, Size: 1, MimeType: "audio/ogg", FileReference: []byte{byte(counts.reads)},
							Attributes: []tg.DocumentAttributeClass{
								&tg.DocumentAttributeFilename{FileName: "recording.ogg"},
								&tg.DocumentAttributeAudio{Voice: true, Duration: 12, Title: "Title", Performer: "Artist"},
							},
						},
					}}},
				}
			case *tg.UploadGetFileRequest:
				counts.downloads++
				ref := req.Location.(*tg.InputDocumentFileLocation).FileReference
				if slices.Equal(ref, []byte{1}) {
					return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
				}
				if !slices.Equal(ref, []byte{2}) {
					t.Fatalf("unexpected file reference: %v", ref)
				}
				out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: []byte("abc")}
			default:
				t.Fatalf("unexpected RPC %T", in)
			}
			return nil
		})),
	}
	close(client.ready)

	return client, counts
}

func TestDocumentAudioMetadata(t *testing.T) {
	for _, voice := range []bool{false, true} {
		doc := &tg.Document{MimeType: "application/octet-stream", Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: "recording.ogg"},
			&tg.DocumentAttributeAudio{Voice: voice, Duration: 12, Title: "Title", Performer: "Artist"},
		}}
		if kind := documentType(doc); kind != "audio" {
			t.Fatalf("document type = %q", kind)
		}
		want := AudioMetadata{Voice: voice, DurationSeconds: 12, Title: "Title", Performer: "Artist", Source: "Channel"}
		if got := documentAudioMetadata(doc, "Channel"); got != want {
			t.Fatalf("metadata = %+v, want %+v", got, want)
		}
	}
	doc := &tg.Document{MimeType: "audio/ogg"}
	if got := documentAudioMetadata(doc, "Channel"); got != (AudioMetadata{Source: "Channel"}) {
		t.Fatalf("metadata-less Ogg = %+v", got)
	}
}

func TestDownloadMediaLargeVideoLimitBeforeAllocatingPayload(t *testing.T) {
	// Arrange
	const size = 1_092_002_221
	for _, tc := range []struct {
		name      string
		limit     int64
		wantReads int
	}{
		{name: "default 512 MiB", limit: 512 << 20},
		{name: "one byte below file", limit: size - 1},
		{name: "exact boundary", limit: size, wantReads: 1},
		{name: "unlimited", wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			sentinel := context.Canceled
			client := &Client{
				ready: make(chan struct{}), log: logger.NewLogger(), downloader: downloader.NewDownloader(),
				api: tg.NewClient(testInvoker(func(context.Context, bin.Encoder, bin.Decoder) error {
					reads++
					return sentinel
				})),
			}
			close(client.ready)
			msg := &tg.Message{ID: 5, Media: &tg.MessageMediaDocument{
				Document: &tg.Document{ID: 42, Size: size, MimeType: "video/mp4"},
			}}

			// Act
			file, err := client.downloadMedia(t.Context(), msg, tc.limit, nil)

			// Assert
			if file != nil || err == nil || reads != tc.wantReads {
				t.Fatalf("file=%v, Telegram requests=%d, error=%v", file, reads, err)
			}
			if tc.wantReads == 0 && !strings.Contains(err.Error(), "file is too large") {
				t.Fatalf("size guard error = %v", err)
			}
		})
	}
}
