package telegram

import (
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
