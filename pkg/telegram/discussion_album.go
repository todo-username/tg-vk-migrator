package telegram

import (
	"context"

	"github.com/gotd/td/tg"
)

// DiscussionAlbum сопоставляет автопересланные элементы обсуждения с сообщениями канала, кроме
// корневого.
type DiscussionAlbum struct {
	DiscussionID int64
	Members      map[int]int
}

func (c *Client) GetDiscussionAlbum(ctx context.Context, channelID int64, threadID int) (DiscussionAlbum, error) {
	channel, err := c.ResolveChannel(ctx, channelID)
	if err != nil {
		return DiscussionAlbum{}, err
	}

	var result *tg.MessagesDiscussionMessage
	err = c.call(ctx, func(api *tg.Client) error {
		var err error
		result, err = api.MessagesGetDiscussionMessage(ctx, &tg.MessagesGetDiscussionMessageRequest{
			Peer: inputPeer(channel), MsgID: threadID,
		})

		return err
	})
	if err != nil {
		return DiscussionAlbum{}, err
	}

	return discussionAlbum(result.Messages, channel.ChannelID, threadID), nil
}

func discussionAlbum(messages []tg.MessageClass, channelID int64, threadID int) DiscussionAlbum {
	if len(messages) == 0 {
		return DiscussionAlbum{}
	}

	// Telegram возвращает корень обсуждения последним сообщением.
	root, ok := messages[len(messages)-1].(*tg.Message)
	if !ok {
		return DiscussionAlbum{}
	}

	peer, ok := root.PeerID.(*tg.PeerChannel)
	group, grouped := root.GetGroupedID()
	if !ok || peer.ChannelID == channelID || !grouped || group == 0 || forwardedChannelPost(root, channelID) != threadID {
		return DiscussionAlbum{}
	}

	album := DiscussionAlbum{DiscussionID: peer.ChannelID, Members: make(map[int]int)}
	for _, raw := range messages[:len(messages)-1] {
		message, ok := raw.(*tg.Message)
		if !ok || message.ID == root.ID || message.GroupedID != group {
			continue
		}

		if source, ok := message.PeerID.(*tg.PeerChannel); !ok || source.ChannelID != peer.ChannelID {
			continue
		}

		if id := forwardedChannelPost(message, channelID); id > 0 && id != threadID {
			album.Members[message.ID] = id
		}
	}

	return album
}

func forwardedChannelPost(message *tg.Message, channelID int64) int {
	header, ok := message.GetFwdFrom()
	if !ok {
		return 0
	}

	source, ok := header.FromID.(*tg.PeerChannel)
	if !ok {
		source, ok = header.SavedFromPeer.(*tg.PeerChannel)
	}

	if ok && source.ChannelID == channelID {
		return header.ChannelPost
	}

	return 0
}
