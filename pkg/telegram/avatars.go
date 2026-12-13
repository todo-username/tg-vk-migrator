package telegram

import (
	"context"
	"fmt"

	"github.com/gotd/td/tg"
)

type Avatar struct {
	PhotoID int64
	photo   *tg.Photo
}

func (c *Client) ChannelAvatar(ctx context.Context, channelID int64) (*Avatar, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	full, _, err := c.fullChannel(ctx, channel)
	if err != nil {
		return nil, err
	}

	return avatarFromPhoto(full.ChatPhoto), nil
}

func (c *Client) fullChannel(ctx context.Context, input *tg.InputChannel) (*tg.ChannelFull, *tg.Channel, error) {
	var full *tg.MessagesChatFull
	err := c.call(ctx, func(api *tg.Client) error {
		var err error
		full, err = api.ChannelsGetFullChannel(ctx, input)

		return err
	})
	if err != nil {
		return nil, nil, err
	}

	info, ok := full.FullChat.(*tg.ChannelFull)
	if !ok || info.ID != input.ChannelID {
		return nil, nil, fmt.Errorf("unexpected Telegram full channel for %d", input.ChannelID)
	}

	linkedID, _ := info.GetLinkedChatID()
	var current *tg.Channel
	for _, raw := range full.Chats {
		chat, ok := raw.(*tg.Channel)
		if !ok {
			continue
		}

		if chat.ID == input.ChannelID {
			current = chat
		}

		if chat.ID == linkedID && !chat.Min && chat.Megagroup {
			if hash, ok := chat.GetAccessHash(); ok {
				c.channelsMu.Lock()
				c.channels[chat.ID] = &channelInfo{
					input:    &tg.InputChannel{ChannelID: chat.ID, AccessHash: hash},
					title:    chat.Title,
					username: chat.Username,
				}
				c.channelsMu.Unlock()
			}
		}
	}

	if current == nil {
		return nil, nil, fmt.Errorf("Telegram returned no details for channel %d", input.ChannelID)
	}

	return info, current, nil
}

// LinkedDiscussionID возвращает идентификатор группы из полной информации исходного канала.
func (c *Client) LinkedDiscussionID(ctx context.Context, channelID int64) (int64, error) {
	input, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return 0, err
	}

	full, chat, err := c.fullChannel(ctx, input)
	if err != nil {
		return 0, err
	}

	linked, ok := full.GetLinkedChatID()
	linked = RawChannelID(linked)
	if !chat.Broadcast || !ok || linked == input.ChannelID {
		return 0, nil
	}

	return linked, nil
}

// ChatAvatar принимает знаковые ID чатов Telegram. У супергрупп префикс -100.
func (c *Client) ChatAvatar(ctx context.Context, chatID int64) (*Avatar, error) {
	if chatID <= -1_000_000_000_000 {
		return c.supergroupAvatar(ctx, chatID)
	}

	var full *tg.MessagesChatFull
	err := c.call(ctx, func(api *tg.Client) error {
		var err error
		full, err = api.MessagesGetFullChat(ctx, -chatID)

		return err
	})
	if err != nil {
		return nil, err
	}

	chat, ok := full.FullChat.(*tg.ChatFull)
	if !ok {
		return nil, fmt.Errorf("unexpected Telegram chat type %T", full.FullChat)
	}

	return avatarFromPhoto(chat.ChatPhoto), nil
}

func (c *Client) supergroupAvatar(ctx context.Context, chatID int64) (*Avatar, error) {
	input, err := c.ResolveChannel(ctx, chatID)
	if err != nil {
		return nil, err
	}

	full, chat, err := c.fullChannel(ctx, input)
	if err != nil {
		return nil, err
	}

	if chat.Megagroup {
		return avatarFromPhoto(full.ChatPhoto), nil
	}

	linkedID, ok := full.GetLinkedChatID()
	if !chat.Broadcast || !ok || linkedID == 0 || linkedID == input.ChannelID {
		return nil, fmt.Errorf("Telegram %d is not a group with an avatar source; specify the discussion chat ID", chatID)
	}

	linked, err := c.ResolveChannel(ctx, linkedID)
	if err != nil {
		return nil, fmt.Errorf("resolve linked discussion for Telegram channel %d: %w", chatID, err)
	}

	full, chat, err = c.fullChannel(ctx, linked)
	if err != nil {
		return nil, err
	}

	if !chat.Megagroup {
		return nil, fmt.Errorf("linked Telegram chat %d is not a supergroup", linkedID)
	}

	return avatarFromPhoto(full.ChatPhoto), nil
}

func avatarFromPhoto(raw tg.PhotoClass) *Avatar {
	photo, ok := raw.(*tg.Photo)
	if !ok {
		return nil
	}

	return &Avatar{PhotoID: photo.ID, photo: photo}
}

func (c *Client) DownloadAvatar(ctx context.Context, avatar *Avatar) ([]byte, error) {
	file, err := c.downloadMedia(ctx, &tg.Message{Media: &tg.MessageMediaPhoto{Photo: avatar.photo}}, 0, nil)
	if err != nil {
		return nil, err
	}

	return file.Data, nil
}
