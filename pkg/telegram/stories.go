package telegram

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/gotd/td/tg"
)

// ActiveStories returns the IDs of public, unprotected stories in publication order.
func (c *Client) ActiveStories(ctx context.Context, channelID int64) ([]int, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	var response *tg.StoriesPeerStories
	err = c.call(ctx, func(api *tg.Client) error {
		var err error
		response, err = api.StoriesGetPeerStories(ctx, inputPeer(channel))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read active Telegram stories: %w", err)
	}

	now := time.Now()
	var ids []int
	for _, item := range response.Stories.Stories {
		if story, ok := item.(*tg.StoryItem); ok && transferableStory(story, now) {
			ids = append(ids, story.ID)
		}
	}
	sort.Ints(ids)
	return ids, nil
}

func (c *Client) DownloadStory(ctx context.Context, channelID int64, storyID int, maxFileSize int64) (*DownloadedFile, time.Time, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, time.Time{}, err
	}
	var response *tg.StoriesStories
	err = c.call(ctx, func(api *tg.Client) error {
		var err error
		response, err = api.StoriesGetStoriesByID(ctx, &tg.StoriesGetStoriesByIDRequest{
			Peer: inputPeer(channel),
			ID:   []int{storyID},
		})
		return err
	})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read Telegram story %d: %w", storyID, err)
	}
	for _, item := range response.Stories {
		story, ok := item.(*tg.StoryItem)
		if !ok || story.ID != storyID {
			continue
		}
		if story.Noforwards {
			return nil, time.Time{}, fmt.Errorf("Telegram story %d is protected from forwarding and saving", storyID)
		}
		if !transferableStory(story, time.Now()) {
			break
		}
		file, err := c.downloadMedia(ctx, &tg.Message{ID: storyID, Media: story.Media}, maxFileSize)
		if err == nil && file.Type != "photo" && file.Type != "video" {
			return nil, time.Time{}, fmt.Errorf("unsupported Telegram story media type %s", file.Type)
		}
		return file, time.Unix(int64(story.ExpireDate), 0), err
	}
	return nil, time.Time{}, fmt.Errorf("Telegram story %d is unavailable, expired, or restricted", storyID)
}

func transferableStory(story *tg.StoryItem, now time.Time) bool {
	for _, rule := range story.Privacy {
		if _, ok := rule.(*tg.PrivacyValueAllowAll); !ok {
			return false
		}
	}
	return story.Public && !story.Noforwards && !story.CloseFriends && !story.Contacts &&
		!story.SelectedContacts && now.Before(time.Unix(int64(story.ExpireDate), 0))
}
