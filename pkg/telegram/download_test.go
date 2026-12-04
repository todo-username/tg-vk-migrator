package telegram

import (
	"context"
	"slices"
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
		channels:   map[int64]*channelInfo{12: {input: &tg.InputChannel{ChannelID: 12, AccessHash: 34}}},
		api: tg.NewClient(testInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch req := in.(type) {
			case *tg.ChannelsGetMessagesRequest:
				counts.reads++
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
					Messages: []tg.MessageClass{&tg.Message{ID: 5, Media: &tg.MessageMediaDocument{
						Document: &tg.Document{ID: 9, Size: 1, MimeType: "application/octet-stream", FileReference: []byte{byte(counts.reads)}},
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
