package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestDiscussionCommentModeChecksGroupAndSender(t *testing.T) {
	reply := func(id int, peer, sender int64) telegram.Comment {
		return telegram.Comment{Message: telegram.Message{MessageID: id}, DiscussionID: peer, SenderChannelID: sender}
	}
	replies := []telegram.Comment{
		reply(1, 21, 21), reply(2, 21, 22), reply(3, 21, 0), reply(4, 21, 10),
		reply(5, 22, 21), reply(6, 21, 21), reply(7, 22, 22),
	}
	replies[5].ForwardedChannelPostID = 30
	temporary := errors.New("временная ошибка Telegram")
	svc := &MigrationService{tgClient: &MockTGClient{LinkedDiscussionIDFunc: func(_ context.Context, id int64) (int64, error) {
		switch id {
		case 10:
			return -1000000000021, nil
		case 11:
			return 22, nil
		case 12:
			return 0, nil
		default:
			return 0, temporary
		}
	}}}

	for _, tc := range []struct {
		channel int64
		want    []int
		err     error
	}{
		{10, []int{1}, nil}, {11, []int{7}, nil}, {12, nil, nil}, {13, nil, temporary},
	} {
		got, err := svc.discussionComments(t.Context(), tc.channel, []int{30}, replies)

		var ids []int
		for _, comment := range got {
			ids = append(ids, comment.MessageID)
		}
		if !slices.Equal(ids, tc.want) || !errors.Is(err, tc.err) {
			t.Fatalf("канал %d: получили комментарии %v, ошибку %v, ожидали %v, %v", tc.channel, ids, err, tc.want, tc.err)
		}
	}
}
