package telegram

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const storyCatalogRefresh = 15 * time.Minute

type storyCatalog struct {
	mu      sync.Mutex
	pinned  storySource
	archive storySource
}

type storySource struct {
	items map[int]tg.StoryItemClass
	next  time.Time
}

// StoryIDs возвращает публичные истории от старых к новым.
// Ошибка одного источника не мешает переносу доступных историй из остальных.
func (c *Client) StoryIDs(ctx context.Context, channelID int64) ([]int, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	peer := inputPeer(channel)
	var active *tg.StoriesPeerStories
	activeErr := c.call(ctx, func(api *tg.Client) error {
		var err error
		active, err = api.StoriesGetPeerStories(ctx, peer)

		return err
	})

	c.storiesMu.Lock()
	if c.stories == nil {
		c.stories = make(map[int64]*storyCatalog)
	}

	catalog := c.stories[channel.ChannelID]
	if catalog == nil {
		catalog = &storyCatalog{}
		c.stories[channel.ChannelID] = catalog
	}
	c.storiesMu.Unlock()

	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	var result error
	if activeErr != nil {
		result = fmt.Errorf("read active Telegram stories: %w", activeErr)
	}

	refresh := func(source *storySource, name string, fetch func(*tg.Client, int, int) (*tg.StoriesStories, error)) {
		if ctx.Err() != nil || time.Now().Before(source.next) {
			return
		}

		items, err := c.readStoryPages(ctx, fetch)
		source.next = time.Now().Add(storyCatalogRefresh)

		if name == "archive" && tgerr.Is(err, "CHAT_ADMIN_REQUIRED", "PEER_ID_INVALID", "CHANNEL_PRIVATE") {
			source.items = nil

			if c.log != nil {
				c.log.Info("Telegram story archive unavailable", "channel_id", channelID)
			}

			return
		}

		if err != nil {
			source.next = time.Now().Add(time.Minute)

			if source.items == nil {
				source.items = items
			} else {
				maps.Copy(source.items, items)
			}
			result = errors.Join(result, fmt.Errorf("read Telegram story %s: %w", name, err))

			return
		}

		source.items = items
		if c.log != nil {
			c.log.Info("Telegram story catalog refreshed", "channel_id", channelID, "source", name, "items", len(items))
		}
	}

	refresh(&catalog.pinned, "profile", func(api *tg.Client, offset, limit int) (*tg.StoriesStories, error) {
		return api.StoriesGetPinnedStories(ctx, &tg.StoriesGetPinnedStoriesRequest{Peer: peer, OffsetID: offset, Limit: limit})
	})

	refresh(&catalog.archive, "archive", func(api *tg.Client, offset, limit int) (*tg.StoriesStories, error) {
		return api.StoriesGetStoriesArchive(ctx, &tg.StoriesGetStoriesArchiveRequest{Peer: peer, OffsetID: offset, Limit: limit})
	})

	items := make(map[int]tg.StoryItemClass)
	maps.Copy(items, catalog.archive.items)
	maps.Copy(items, catalog.pinned.items)

	if active != nil {
		for _, item := range active.Stories.Stories {
			items[item.GetID()] = item
		}
	}

	var skipped []int
	for id, item := range items {
		if _, ok := item.(*tg.StoryItemSkipped); ok {
			skipped = append(skipped, id)
		}
	}
	slices.Sort(skipped)

	for ids := range slices.Chunk(skipped, 100) {
		full, err := c.storiesByID(ctx, channel, ids)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}

		for _, item := range full {
			id := item.GetID()

			if _, found := slices.BinarySearch(ids, id); !found {
				continue
			}

			items[id] = item
			for _, source := range []*storySource{&catalog.pinned, &catalog.archive} {
				if _, skipped := source.items[id].(*tg.StoryItemSkipped); skipped {
					source.items[id] = item
				}
			}
		}
	}
	dates := make(map[int]int)

	var ids []int
	for id, item := range items {
		if story, ok := item.(*tg.StoryItem); ok && transferableStory(story) {
			ids = append(ids, id)
			dates[id] = story.Date
		}
	}

	slices.SortFunc(ids, func(a, b int) int {
		if byDate := cmp.Compare(dates[a], dates[b]); byDate != 0 {
			return byDate
		}

		return cmp.Compare(a, b)
	})

	return ids, result
}

func (c *Client) readStoryPages(ctx context.Context, fetch func(*tg.Client, int, int) (*tg.StoriesStories, error)) (map[int]tg.StoryItemClass, error) {
	const limit = 100
	items := make(map[int]tg.StoryItemClass)
	offset := 0
	for {
		var page *tg.StoriesStories
		err := c.call(ctx, func(api *tg.Client) error {
			var err error
			page, err = fetch(api, offset, limit)

			return err
		})
		if err != nil {
			return items, err
		}

		for _, id := range page.PinnedToTop {
			if _, found := items[id]; !found && id > 0 {
				items[id] = &tg.StoryItemSkipped{ID: id}
			}
		}

		if len(page.Stories) == 0 {
			return items, nil
		}

		next := page.Stories[len(page.Stories)-1].GetID()
		for _, item := range page.Stories {
			items[item.GetID()] = item
		}

		if next <= 0 || offset != 0 && next >= offset {
			return items, fmt.Errorf("Telegram story pagination did not advance from %d", offset)
		}

		offset = next
	}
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

		if !transferableStory(story) {
			break
		}

		expiresAt := time.Unix(int64(story.ExpireDate), 0)
		file, err := c.downloadMedia(ctx, &tg.Message{ID: storyID, Media: story.Media}, maxFileSize, func(ctx context.Context) (tg.MessageMediaClass, error) {
			fresh, err := c.storiesByID(ctx, channel, []int{storyID})
			if err != nil {
				return nil, err
			}

			for _, item := range fresh {
				if updated, ok := item.(*tg.StoryItem); ok && updated.ID == storyID && transferableStory(updated) {
					expiresAt = time.Unix(int64(updated.ExpireDate), 0)

					return updated.Media, nil
				}
			}

			return nil, fmt.Errorf("Telegram story %d is unavailable or restricted", storyID)
		})
		if err == nil && file.Type != "photo" && file.Type != "video" {
			return nil, time.Time{}, fmt.Errorf("unsupported Telegram story media type %s", file.Type)
		}

		return file, expiresAt, err
	}

	return nil, time.Time{}, fmt.Errorf("Telegram story %d is unavailable or restricted", storyID)
}

func transferableStory(story *tg.StoryItem) bool {
	for _, rule := range story.Privacy {
		if _, ok := rule.(*tg.PrivacyValueAllowAll); !ok {
			return false
		}
	}

	return story.Public && !story.Noforwards && !story.CloseFriends && !story.Contacts &&
		!story.SelectedContacts
}
