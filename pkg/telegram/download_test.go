package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

			file, err := client.downloadMedia(t.Context(), msg, tc.limit, nil)

			if file != nil || err == nil || reads != tc.wantReads {
				t.Fatalf("file=%v, Telegram requests=%d, error=%v", file, reads, err)
			}
			if tc.wantReads == 0 && !strings.Contains(err.Error(), "file is too large") {
				t.Fatalf("size guard error = %v", err)
			}
		})
	}
}

func TestDownloadMediaPhotoAttemptDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := postMediaTestClient(testInvoker(func(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(46 * time.Second):
				return errors.New("RPC was not canceled")
			}
		}))
		msg := &tg.Message{ID: 5, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(9, 1)}}
		start := time.Now()

		file, err := client.downloadMedia(t.Context(), msg, 10, nil)

		if file != nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 45*time.Second {
			t.Fatalf("file=%v error=%v elapsed=%s", file, err, time.Since(start))
		}
	})
}

func TestDownloadMediaPhotoAlternatives(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available string
		cancel    bool
		flood     bool
		want      []string
		err       error
	}{
		{name: "largest available", available: "w", want: []string{"w"}},
		{name: "flood wait before retrying the same size", available: "w", flood: true, want: []string{"w", "w"}},
		{name: "largest hangs", available: "y", want: []string{"w", "y"}},
		{name: "both larger sizes unavailable", available: "x", want: []string{"w", "y", "x"}},
		{name: "all full variants unavailable", want: []string{"w", "y", "x"}, err: context.DeadlineExceeded},
		{name: "parent canceled", cancel: true, want: []string{"w"}, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				photo := postMediaPhoto(9, 1)
				photo.Sizes = append(photo.Sizes, &tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1}},
					&tg.PhotoSize{Type: "x", W: 800, H: 600, Size: 1},
					&tg.PhotoSize{Type: "w", W: 2560, H: 1920, Size: 1},
					&tg.PhotoSizeProgressive{Type: "y", W: 1280, H: 960, Sizes: []int{1}},
					&tg.PhotoSize{Type: "d", W: 400, H: 400})
				msg := &tg.Message{ID: 5, Media: &tg.MessageMediaPhoto{Photo: photo}}
				var attempts []string
				client := postMediaTestClient(testInvoker(func(rpcCtx context.Context, in bin.Encoder, out bin.Decoder) error {
					location := in.(*tg.UploadGetFileRequest).Location.(*tg.InputPhotoFileLocation)
					attempts = append(attempts, location.ThumbSize)
					if tc.flood && len(attempts) == 1 {
						return tgerr.New(420, "FLOOD_WAIT_2")
					}
					if location.ThumbSize == tc.available {
						out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte(tc.available)}
						return nil
					}
					if tc.cancel {
						cancel()
					}
					if location.ThumbSize == "w" {
						<-rpcCtx.Done()
						return rpcCtx.Err()
					}

					return tgerr.New(400, "LOCATION_INVALID")
				}))

				start := time.Now()

				file, err := client.downloadMedia(ctx, msg, 10, nil)

				if tc.flood && time.Since(start) < 2*time.Second || !errors.Is(err, tc.err) || !slices.Equal(attempts, tc.want) ||
					(tc.err != nil && file != nil) || (tc.err == nil && (file == nil || string(file.Data) != tc.available)) {
					t.Fatalf("file=%v error=%v attempts=%v", file, err, attempts)
				}
			})
		})
	}
}
