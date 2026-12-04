package telegram

import (
	"context"
	"fmt"
	"slices"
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
	var ids, skipped []int
	for _, item := range response.Stories.Stories {
		switch story := item.(type) {
		case *tg.StoryItem:
			if transferableStory(story, now) {
				ids = append(ids, story.ID)
			}
		case *tg.StoryItemSkipped:
			if now.Before(time.Unix(int64(story.ExpireDate), 0)) {
				skipped = append(skipped, story.ID)
			}
		}
	}
	if len(skipped) > 0 {
		full, err := c.storiesByID(ctx, channel, skipped)
		if err != nil {
			return nil, err
		}
		for _, item := range full {
			if story, ok := item.(*tg.StoryItem); ok && slices.Contains(skipped, story.ID) && transferableStory(story, time.Now()) {
				ids = append(ids, story.ID)
			}
		}
	}
	sort.Ints(ids)
	return slices.Compact(ids), nil
}

func (c *Client) storiesByID(ctx context.Context, channel *tg.InputChannel, ids []int) ([]tg.StoryItemClass, error) {
	var response *tg.StoriesStories
	err := c.call(ctx, func(api *tg.Client) error {
		var err error
		response, err = api.StoriesGetStoriesByID(ctx, &tg.StoriesGetStoriesByIDRequest{
			Peer: inputPeer(channel),
			ID:   ids,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read Telegram stories %v: %w", ids, err)
	}
	return response.Stories, nil
}

func (c *Client) DownloadStory(ctx context.Context, channelID int64, storyID int, maxFileSize int64) (*DownloadedFile, time.Time, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, time.Time{}, err
	}
	stories, err := c.storiesByID(ctx, channel, []int{storyID})
	if err != nil {
		return nil, time.Time{}, err
	}
	for _, item := range stories {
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
		expiresAt := time.Unix(int64(story.ExpireDate), 0)
		file, err := c.downloadMedia(ctx, &tg.Message{ID: storyID, Media: story.Media}, maxFileSize, func(ctx context.Context) (tg.MessageMediaClass, error) {
			fresh, err := c.storiesByID(ctx, channel, []int{storyID})
			if err != nil {
				return nil, err
			}
			for _, item := range fresh {
				if updated, ok := item.(*tg.StoryItem); ok && updated.ID == storyID && transferableStory(updated, time.Now()) {
					expiresAt = time.Unix(int64(updated.ExpireDate), 0)
					return updated.Media, nil
				}
			}
			return nil, fmt.Errorf("Telegram story %d is unavailable, expired, or restricted", storyID)
		})
		if err == nil && file.Type != "photo" && file.Type != "video" {
			return nil, time.Time{}, fmt.Errorf("unsupported Telegram story media type %s", file.Type)
		}
		return file, expiresAt, err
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
