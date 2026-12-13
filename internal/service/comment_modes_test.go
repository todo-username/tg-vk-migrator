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
		reply(1, 21, 21), reply(2, 21, 22), reply(3, 21, 0), reply(4, -1000000000021, -1000000000010),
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
		{10, []int{1, 4}, nil}, {11, []int{7}, nil}, {12, nil, nil}, {13, nil, temporary},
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

func TestDiscussionCommentModeTraversesAvailableReplyChain(t *testing.T) {
	const depth = 10000
	var calls int
	svc := &MigrationService{tgClient: &MockTGClient{LinkedDiscussionIDFunc: func(context.Context, int64) (int64, error) {
		calls++
		return 21, nil
	}}}
	comment := func(id, parent int, sender int64) telegram.Comment {
		return telegram.Comment{Message: telegram.Message{MessageID: id}, DiscussionID: 21, SenderChannelID: sender, ReplyToID: parent}
	}
	replies := []telegram.Comment{
		comment(1, 0, 21), comment(2, 1, 0), comment(3, 2, 10), comment(4, 3, 21),
		comment(5, 0, 22), comment(6, 5, 21),
		comment(7, 7, 21), comment(8, 9, 0), comment(9, 8, 0), comment(10, 9, 21),
		comment(12, 11, 0), comment(13, 12, 21),
		comment(14, 1, 21), comment(15, 14, 0), comment(16, 15, 10),
		comment(17, 1, 0), comment(18, 17, 21),
	}
	replies[12].ForwardedChannelPostID = 30
	replies[15].DiscussionID = 22
	for id := 19; id < 19+depth; id++ {
		replies = append(replies, comment(id, id-1, 0))
	}
	replies = append(replies, comment(19+depth, 18+depth, 21), comment(20+depth, 18+depth, 10))

	got, err := svc.discussionComments(t.Context(), 10, []int{30}, replies)

	want := [][2]int{{1, 0}, {3, 1}, {4, 3}, {6, 0}, {7, 0}, {10, 0}, {13, 0}, {16, 0}, {18, 0}, {19 + depth, 18}, {20 + depth, 18}}
	var links [][2]int
	for _, reply := range got {
		links = append(links, [2]int{reply.MessageID, reply.ReplyToID})
	}
	if err != nil || calls != 1 || !slices.Equal(links, want) {
		t.Fatalf("связи %v, запросов группы %d, ошибка %v, ожидались %v", links, calls, err, want)
	}
}
