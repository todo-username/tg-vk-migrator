package telegram

import (
	"context"
	"slices"

	"github.com/gotd/td/bin"
	"testing"
	"time"

	"github.com/gotd/td/tg"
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
		{"close friends", tg.StoryItem{CloseFriends: true, ExpireDate: expires}, false},
		{"expired", tg.StoryItem{Public: true, ExpireDate: int(now.Add(-time.Hour).Unix())}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transferableStory(&tc.story, now); got != tc.want {
				t.Fatalf("transferableStory = %t, want %t", got, tc.want)
			}
		})
	}
}

type testInvoker func(context.Context, bin.Encoder, bin.Decoder) error

func (f testInvoker) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	return f(ctx, in, out)
}

func TestActiveStoriesResolvesSkippedItemsBeforeFiltering(t *testing.T) {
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

	ids, err := client.ActiveStories(t.Context(), 12)

	if err != nil || !slices.Equal(ids, []int{4, 9}) || calls != 2 {
		t.Fatalf("active stories = %v, RPC calls = %d, error = %v", ids, calls, err)
	}
}
