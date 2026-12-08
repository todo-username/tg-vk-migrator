package telegram

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestTransferableStory(t *testing.T) {
	now := time.Now()
	expires := int(now.Add(time.Hour).Unix())
	for _, tc := range []struct {
		name  string
		story tg.StoryItem
		want  bool
	}{
		{"public", tg.StoryItem{Public: true, ExpireDate: expires}, true},
		{"protected", tg.StoryItem{Public: true, Noforwards: true, ExpireDate: expires}, false},
		{"close friends", tg.StoryItem{Public: true, CloseFriends: true, ExpireDate: expires}, false},
		{"selected contacts", tg.StoryItem{Public: true, SelectedContacts: true}, false},
		{"expired", tg.StoryItem{Public: true, ExpireDate: int(now.Add(-time.Hour).Unix())}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transferableStory(&tc.story); got != tc.want {
				t.Fatalf("transferableStory = %t, want %t", got, tc.want)
			}
		})
	}
}

type testInvoker func(context.Context, bin.Encoder, bin.Decoder) error

func (f testInvoker) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	return f(ctx, in, out)
}

func TestStoryIDsResolvesSkippedItemsBeforeFiltering(t *testing.T) {
	expires := int(time.Now().Add(time.Hour).Unix())
	calls := 0
	client := &Client{
		ready:    make(chan struct{}),
		channels: map[int64]*channelInfo{12: {input: &tg.InputChannel{ChannelID: 12, AccessHash: 34}}},
		api: tg.NewClient(testInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			calls++
			switch req := in.(type) {
			case *tg.StoriesGetPeerStoriesRequest:
				out.(*tg.StoriesPeerStories).Stories.Stories = []tg.StoryItemClass{
					&tg.StoryItem{ID: 9, Public: true, ExpireDate: expires},
					&tg.StoryItemSkipped{ID: 4, ExpireDate: expires},
					&tg.StoryItemSkipped{ID: 5, ExpireDate: expires},
					&tg.StoryItemSkipped{ID: 6, ExpireDate: expires},
				}
			case *tg.StoriesGetPinnedStoriesRequest, *tg.StoriesGetStoriesArchiveRequest:
			case *tg.StoriesGetStoriesByIDRequest:
				if !slices.Equal(req.ID, []int{4, 5, 6}) {
					t.Errorf("requested skipped stories = %v", req.ID)
				}
				out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{
					&tg.StoryItem{ID: 4, Public: true, ExpireDate: expires},
					&tg.StoryItem{ID: 5, Public: true, Noforwards: true, ExpireDate: expires},
					&tg.StoryItemDeleted{ID: 6},
				}
			default:
				t.Fatalf("unexpected RPC %T", in)
			}
			return nil
		})),
	}
	close(client.ready)

	ids, err := client.StoryIDs(t.Context(), 12)

	if err != nil || !slices.Equal(ids, []int{4, 9}) || calls != 4 {
		t.Fatalf("active stories = %v, RPC calls = %d, error = %v", ids, calls, err)
	}
}

func TestStoryIDsMergePagesAndCacheHistory(t *testing.T) {
	for _, denied := range []bool{false, true} {
		name := "archive available"
		if denied {
			name = "archive forbidden"
		}
		t.Run(name, func(t *testing.T) {
			var pinned, archive []int
			active, byID := 0, 0
			client := &Client{
				ready:    make(chan struct{}),
				channels: map[int64]*channelInfo{12: {input: &tg.InputChannel{ChannelID: 12, AccessHash: 34}}},
				api: tg.NewClient(testInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
					switch req := in.(type) {
					case *tg.StoriesGetPeerStoriesRequest:
						active++
						out.(*tg.StoriesPeerStories).Stories.Stories = []tg.StoryItemClass{&tg.StoryItem{ID: 9, Date: 100, Public: true}}
					case *tg.StoriesGetPinnedStoriesRequest:
						pinned = append(pinned, req.OffsetID)
						switch req.OffsetID {
						case 0:
							out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{&tg.StoryItem{ID: 9, Date: 100, Public: true}, &tg.StoryItem{ID: 5, Date: 50, Public: true, ExpireDate: 1}}
						case 5:
							out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{&tg.StoryItemSkipped{ID: 4, ExpireDate: 1}}
						}
					case *tg.StoriesGetStoriesArchiveRequest:
						archive = append(archive, req.OffsetID)
						if denied {
							return tgerr.New(400, "CHAT_ADMIN_REQUIRED")
						}
						switch req.OffsetID {
						case 0:
							out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{&tg.StoryItem{ID: 5, Date: 50, Public: true}, &tg.StoryItem{ID: 3, Date: 20, Public: true, Noforwards: true}}
						case 3:
							out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{&tg.StoryItem{ID: 2, Date: 10, Public: true, ExpireDate: 1}}
						}
					case *tg.StoriesGetStoriesByIDRequest:
						byID++
						if !slices.Equal(req.ID, []int{4}) {
							t.Errorf("запрошены истории %v", req.ID)
						}
						out.(*tg.StoriesStories).Stories = []tg.StoryItemClass{&tg.StoryItem{ID: 4, Date: 60, Public: true}}
					default:
						t.Fatalf("неожиданный запрос %T", in)
					}
					return nil
				})),
			}
			close(client.ready)
			wantIDs, wantArchive := []int{2, 5, 4, 9}, []int{0, 3, 2}
			if denied {
				wantIDs, wantArchive = []int{5, 4, 9}, []int{0}
			}

			first, firstErr := client.StoryIDs(t.Context(), 12)
			second, secondErr := client.StoryIDs(t.Context(), 12)

			if firstErr != nil || secondErr != nil || !slices.Equal(first, wantIDs) || !slices.Equal(second, wantIDs) ||
				!slices.Equal(pinned, []int{0, 5, 4}) || !slices.Equal(archive, wantArchive) || active != 2 || byID != 1 {
				t.Fatalf("истории %v/%v, ошибки %v/%v, смещения профиля %v, архива %v, активных запросов %d",
					first, second, firstErr, secondErr, pinned, archive, active)
			}
		})
	}
}
