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
	telegramclient "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func postMediaTestClient(invoker tg.Invoker) *Client {
	client := &Client{
		ready:      make(chan struct{}),
		log:        logger.NewLogger(),
		downloader: downloader.NewDownloader(),
		channels:   map[int64]*channelInfo{12: {input: &tg.InputChannel{ChannelID: 12}}},
		api:        tg.NewClient(invoker),
	}
	close(client.ready)
	return client
}

func postMediaPhoto(id int64, reference byte) *tg.Photo {
	return &tg.Photo{
		ID: id, FileReference: []byte{reference},
		Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "m", W: 1, H: 1, Size: 1}},
	}
}

func TestPostMediaDownloaderRPCCountsAndOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ids       []int
		indexes   []int
		files     []int64
		missingID int
		singleRPC int
		batchRPC  int
	}{
		{name: "empty"},
		{name: "single", ids: []int{1}, indexes: []int{0}, files: []int64{1}, singleRPC: 1, batchRPC: 1},
		{
			name: "album",
			ids:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, indexes: make([]int, 10),
			files: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, singleRPC: 10, batchRPC: 1,
		},
		{name: "rich message", ids: []int{11, 11}, indexes: []int{1, 2}, files: []int64{101, 102}, singleRPC: 2, batchRPC: 1},
		{name: "partial response", ids: []int{1, 2}, indexes: []int{0, 0}, files: []int64{1}, missingID: 2, singleRPC: 2, batchRPC: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests [][]int
			var files []int64
			client := postMediaTestClient(testInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				switch req := in.(type) {
				case *tg.ChannelsGetMessagesRequest:
					var ids []int
					var messages []tg.MessageClass
					for _, input := range req.ID {
						id := input.(*tg.InputMessageID).ID
						ids = append(ids, id)
						if id == tc.missingID {
							continue
						}
						msg := &tg.Message{ID: id, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(int64(id), 1)}}
						if id == 11 {
							msg.SetRichMessage(tg.RichMessage{
								Blocks: []tg.PageBlockClass{&tg.PageBlockPhoto{PhotoID: 101}, &tg.PageBlockPhoto{PhotoID: 102}},
								Photos: []tg.PhotoClass{postMediaPhoto(101, 1), postMediaPhoto(102, 1)},
							})
						}
						messages = append(messages, msg)
					}
					requests = append(requests, ids)
					slices.Reverse(messages)
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: messages}
				case *tg.UploadGetFileRequest:
					files = append(files, req.Location.(*tg.InputPhotoFileLocation).ID)
					out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte{1}}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}))

			for _, batched := range []bool{false, true} {
				requests, files = nil, nil
				batch := client.PostMediaDownloader(12, tc.ids)
				if len(requests) != 0 {
					t.Fatal("metadata fetched eagerly")
				}
				for i, id := range tc.ids {
					var err error
					if batched {
						_, err = batch(t.Context(), id, tc.indexes[i], 100)
					} else {
						_, err = client.DownloadMedia(t.Context(), 12, id, tc.indexes[i], 100)
					}
					if id == tc.missingID {
						if err == nil || !strings.Contains(err.Error(), "not found") {
							t.Fatalf("missing message: %v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}
				var wantRequests [][]int
				if batched && tc.batchRPC > 0 {
					wantRequests = [][]int{slices.Compact(slices.Clone(tc.ids))}
				} else if !batched {
					for _, id := range tc.ids {
						wantRequests = append(wantRequests, []int{id})
					}
				}
				if !slices.EqualFunc(requests, wantRequests, slices.Equal[[]int]) || !slices.Equal(files, tc.files) {
					t.Fatalf("batch=%t: requests=%v, files=%v", batched, requests, files)
				}
				if !batched && len(requests) != tc.singleRPC {
					t.Fatalf("single RPCs=%d, want %d", len(requests), tc.singleRPC)
				}
			}
		})
	}
}

func TestPostMediaRefreshOnlyAffectedMessage(t *testing.T) {
	for _, change := range []string{"fresh reference", "deleted", "replaced"} {
		t.Run(change, func(t *testing.T) {
			var uploaded []int64
			var sources []messageRequestSource
			client := postMediaTestClient(testInvoker(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				switch req := in.(type) {
				case *tg.ChannelsGetMessagesRequest:
					source, _ := ctx.Value(messageRequestSourceKey{}).(messageRequestSource)
					sources = append(sources, source)
					if len(sources) == 1 {
						if len(req.ID) != 2 {
							t.Fatalf("initial batch has %d IDs", len(req.ID))
						}
						out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{
							&tg.Message{ID: 1, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(11, 1)}},
							&tg.Message{ID: 2, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(22, 1)}},
						}}
						return nil
					}
					if len(req.ID) != 1 || req.ID[0].(*tg.InputMessageID).ID != 2 {
						t.Fatalf("unexpected refresh IDs: %v", req.ID)
					}
					var items []tg.MessageClass
					if change != "deleted" {
						id := int64(22)
						if change == "replaced" {
							id = 33
						}
						items = append(items, &tg.Message{ID: 2, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(id, 2)}})
					}
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: items}
				case *tg.UploadGetFileRequest:
					loc := req.Location.(*tg.InputPhotoFileLocation)
					uploaded = append(uploaded, loc.ID)
					if loc.ID == 22 && loc.FileReference[0] == 1 {
						return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
					}
					out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte{1}}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}))

			download := client.PostMediaDownloader(12, []int{1, 2})
			if _, err := download(t.Context(), 1, 0, 100); err != nil {
				t.Fatal(err)
			}
			file, err := download(t.Context(), 2, 0, 100)
			want := []int64{11, 22}
			if change == "fresh reference" {
				want = append(want, 22)
				if err != nil || file == nil {
					t.Fatalf("refresh = %v, %v", file, err)
				}
			} else if err == nil || file != nil {
				t.Fatalf("changed file = %v, %v", file, err)
			}
			if !slices.Equal(sources, []messageRequestSource{mediaMetadataSource, fileReferenceSource}) || !slices.Equal(uploaded, want) {
				t.Fatalf("sources=%v, file requests=%v", sources, uploaded)
			}
		})
	}
}

func TestPostMediaCancelledAndFloodWaitSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := ratelimiter.New(5)
		defer limiter.Stop()
		log := &floodTestLogger{Logger: logger.NewLogger()}
		var attempts []time.Time
		rpc := telegramRateLimit(limiter, log).Handle(telegramclient.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch in.(type) {
			case *tg.ChannelsGetMessagesRequest:
				attempts = append(attempts, time.Now())
				if len(attempts) == 3 || len(attempts) == 4 {
					return tgerr.New(420, "FLOOD_WAIT_2")
				}
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{
					&tg.Message{ID: 1, Media: &tg.MessageMediaPhoto{Photo: postMediaPhoto(11, 1)}},
				}}
			case *tg.UploadGetFileRequest:
				out.(*tg.UploadFileBox).File = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte{1}}
			default:
				t.Fatalf("unexpected RPC %T", in)
			}
			return nil
		}))
		client := postMediaTestClient(rpc)
		for _, background := range []bool{false, true} {
			if _, err := client.GetCommentThreads(WithCommentThreadSource(t.Context(), background), 12, []int{1}); err != nil {
				t.Fatal(err)
			}
		}
		download := client.PostMediaDownloader(12, []int{1})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := download(ctx, 1, 0, 100); !errors.Is(err, context.Canceled) || len(attempts) != 2 {
			t.Fatalf("cancel = %v, attempts = %v", err, attempts)
		}
		if _, err := download(t.Context(), 1, 0, 100); err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(attempts[2:], []time.Time{attempts[2], attempts[2].Add(2 * time.Second), attempts[2].Add(4 * time.Second)}, time.Time.Equal) {
			t.Fatalf("unexpected retry times: %v", attempts)
		}
		var snapshot map[messageRequestSource]messageRequestStats
		for i := 0; i < len(log.fields); i += 2 {
			if log.fields[i] == "sources" {
				snapshot = log.fields[i+1].(map[messageRequestSource]messageRequestStats)
			}
		}
		if snapshot[mediaMetadataSource] != (messageRequestStats{LogicalRequests: 1, RPCAttempts: 2, FloodWaits: 2}) ||
			snapshot[postCommentSource] != (messageRequestStats{LogicalRequests: 1, RPCAttempts: 1}) ||
			snapshot[backgroundCommentSource] != (messageRequestStats{LogicalRequests: 1, RPCAttempts: 1}) {
			t.Fatalf("unexpected counters: %v", snapshot)
		}
	})
}
