package telegram

import (
	"reflect"
	"testing"

	"github.com/gotd/td/tg"
)

func TestDiscussionAlbumUsesProvenanceAndExcludesRoot(t *testing.T) {
	// Arrange
	forward := func(id, post int, peerID, channelID, group int64) *tg.Message {
		m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: peerID}}
		m.SetGroupedID(group)
		m.SetFwdFrom(tg.MessageFwdHeader{
			FromID: &tg.PeerChannel{ChannelID: channelID}, ChannelPost: post,
		})
		return m
	}
	messages := []tg.MessageClass{
		forward(26, 737, 42, 8, 201),
		forward(25, 736, 43, 8, 200),
		forward(24, 736, 42, 9, 200),
		forward(21, 736, 42, 8, 200),
		forward(20, 735, 42, 8, 200),
	}

	// Act
	got := discussionAlbum(messages, 8, 735)

	// Assert
	if got.DiscussionID != 42 || !reflect.DeepEqual(got.Members, map[int]int{21: 736}) {
		t.Fatalf("discussion album = %+v", got)
	}
}

func TestConvertMessageKeepsChannelReplyTarget(t *testing.T) {
	// Arrange
	for _, tc := range []struct {
		name     string
		explicit tg.PeerClass
		want     int64
	}{
		{name: "implicit channel", want: 8},
		{name: "explicit channel", explicit: &tg.PeerChannel{ChannelID: 9}, want: 9},
		{name: "direct chat", explicit: &tg.PeerUser{UserID: 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := &tg.MessageReplyHeader{}
			header.SetReplyToMsgID(7)
			if tc.explicit != nil {
				header.SetReplyToPeerID(tc.explicit)
			}
			message := &tg.Message{ID: 10, Post: true, PeerID: &tg.PeerChannel{ChannelID: 8}}
			message.SetReplyTo(header)

			// Act
			got := convertMessage(message)

			// Assert
			if got.ChannelReply.ChannelID != tc.want || tc.want != 0 && got.ChannelReply.MessageID != 7 {
				t.Fatalf("reply target = %+v, want peer %d", got.ChannelReply, tc.want)
			}
		})
	}
}
