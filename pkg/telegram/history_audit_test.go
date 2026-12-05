package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	telegramclient "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/telegram-vk-migrator/pkg/logger"
)

const auditChannelID = 1975526356

func auditClient(t *testing.T, invoke func(bin.Encoder) (tg.MessagesMessagesClass, error)) *Client {
	t.Helper()
	c := &Client{
		ready: make(chan struct{}),
		log:   logger.NewLogger(),
		channels: map[int64]*channelInfo{
			auditChannelID: {input: &tg.InputChannel{ChannelID: auditChannelID}},
		},
	}
	c.setState(tg.NewClient(telegramclient.InvokeFunc(func(_ context.Context, req bin.Encoder, dst bin.Decoder) error {
		response, err := invoke(req)
		if err == nil {
			dst.(*tg.MessagesMessagesBox).Messages = response
		}
		return err
	})), nil)
	return c
}

func TestAuditHistoryAlbumAcrossPages(t *testing.T) {
	// Arrange. The recorded boundary is 5572, within album 5563–5572.
	const group = 14360258485939818
	const caption = "Подпись фотоальбома"
	var album []tg.MessageClass
	for id := 5572; id >= 5563; id-- {
		msg := &tg.Message{ID: id}
		msg.SetGroupedID(group)
		if id == 5571 {
			msg.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{MimeType: "video/mp4", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}}})
		} else {
			msg.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(id)}})
		}
		if id == 5563 {
			msg.Message = caption
		}
		album = append(album, msg)
	}
	var offsets []int
	c := auditClient(t, func(request bin.Encoder) (tg.MessagesMessagesClass, error) {
		req := request.(*tg.MessagesGetHistoryRequest)
		offsets = append(offsets, req.OffsetID)
		if req.MinID != 5562 {
			t.Fatalf("MinID = %d, want 5562", req.MinID)
		}
		switch req.OffsetID {
		case 0:
			return &tg.MessagesChannelMessages{Messages: album[:1]}, nil
		case 5572:
			return &tg.MessagesChannelMessages{Messages: album[1:]}, nil
		default:
			t.Fatalf("unexpected offset %d", req.OffsetID)
			return nil, nil
		}
	})

	// Act.
	messages, err := c.GetChannelHistory(t.Context(), auditChannelID, 5562)

	// Assert.
	if err != nil || len(messages) != 10 || !slices.Equal(offsets, []int{0, 5572}) {
		t.Fatalf("history: %d messages, offsets %v, error %v", len(messages), offsets, err)
	}
	for i, msg := range messages {
		wantType := "photo"
		if msg.MessageID == 5571 {
			wantType = "video"
		}
		if msg.MessageID != 5563+i || msg.GroupedID != group || len(msg.Media) != 1 || msg.Media[0].Type != wantType {
			t.Fatalf("history message %d: %+v", i, msg)
		}
	}
	if messages[0].Text != caption {
		t.Fatalf("album caption: %q", messages[0].Text)
	}
}

func TestAuditCommentThreadsPerMessage(t *testing.T) {
	// Arrange. Only 719 and 783 have markers; 783 has a confirmed empty branch.
	rpcErr := errors.New("discussion lookup failed")
	for _, lookupErr := range []error{nil, rpcErr} {
		c := auditClient(t, func(request bin.Encoder) (tg.MessagesMessagesClass, error) {
			req := request.(*tg.ChannelsGetMessagesRequest)
			if lookupErr != nil {
				return nil, lookupErr
			}
			var rows []tg.MessageClass
			for _, input := range req.ID {
				msg := &tg.Message{ID: input.(*tg.InputMessageID).ID}
				switch msg.ID {
				case 719:
					msg.SetReplies(tg.MessageReplies{Comments: true, Replies: 3, MaxID: 32, ChannelID: 1966750680})
				case 783:
					msg.SetReplies(tg.MessageReplies{Comments: true, ChannelID: 1966750680})
				}
				rows = append(rows, msg)
			}
			return &tg.MessagesChannelMessages{Messages: rows}, nil
		})

		// Act.
		threads, err := c.GetCommentThreads(t.Context(), auditChannelID, []int{3, 4, 11, 718, 719, 720, 728, 783, 2056, 3884, 3885})

		// Assert.
		if lookupErr != nil {
			if !errors.Is(err, lookupErr) || threads != nil {
				t.Fatalf("lookup returned %v, %v", threads, err)
			}
		} else if err != nil || len(threads) != 2 ||
			threads[719] != (CommentThread{MessageID: 719, ReplyCount: 3, LastReplyID: 32}) ||
			threads[783] != (CommentThread{MessageID: 783}) {
			t.Fatalf("threads = %v, error = %v", threads, err)
		}
	}
}

func TestAuditGetCommentsPagination(t *testing.T) {
	pageErr := errors.New("getReplies failed")
	// The snapshot has no thread with two nonempty pages. Use the actual IDs
	// from thread 719, then vary how a server could paginate those replies.
	messages := func(ids ...int) []tg.MessageClass {
		var rows []tg.MessageClass
		for _, id := range ids {
			rows = append(rows, &tg.Message{ID: id, Message: "Комментарий", PeerID: &tg.PeerChannel{ChannelID: 1966750680}})
		}
		return rows
	}
	inexact := &tg.MessagesChannelMessages{Count: 2, Messages: messages(32, 31)}
	inexact.SetInexact(true)
	fullPageIDs := make([]int, historyBatchSize)
	wantFull := []int{13}
	for i := range fullPageIDs {
		fullPageIDs[i] = 31 + len(fullPageIDs) - 1 - i
		wantFull = append(wantFull, 31+i)
	}
	for _, tc := range []struct {
		name      string
		threadID  int
		first     tg.MessagesMessagesClass
		second    tg.MessagesMessagesClass
		err       error
		errText   string
		want      []int
		wantCalls []int
	}{
		{name: "recorded thread 719", threadID: 719, first: &tg.MessagesMessages{Messages: messages(32, 31, 13)},
			want: []int{13, 31, 32}, wantCalls: []int{0, 13}},
		{name: "short complete page with exact count", threadID: 719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(32, 31, 13)},
			want: []int{13, 31, 32}, wantCalls: []int{0}},
		{name: "full complete page with exact count", threadID: 719,
			first: &tg.MessagesChannelMessages{Count: len(fullPageIDs), Messages: messages(fullPageIDs...)},
			want:  wantFull[1:], wantCalls: []int{0}},
		{name: "full page followed by an overlapping short page", threadID: 719,
			first:  &tg.MessagesChannelMessages{Count: len(wantFull), Messages: messages(fullPageIDs...)},
			second: &tg.MessagesChannelMessages{Count: len(wantFull), Messages: messages(31, 13)},
			want:   wantFull, wantCalls: []int{0, 31}},
		{name: "short nonterminal page with overlap", threadID: 719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(32, 31)},
			second: &tg.MessagesChannelMessages{Count: 3, Messages: messages(31, 13)}, want: []int{13, 31, 32}, wantCalls: []int{0, 31}},
		{name: "exact count changes between pages", threadID: 719, first: &tg.MessagesChannelMessages{Count: 4, Messages: messages(32, 31)},
			second: &tg.MessagesChannelMessages{Count: 3, Messages: messages(13)}, want: []int{13, 31, 32}, wantCalls: []int{0, 31, 13}},
		{name: "short page with inexact count", threadID: 719, first: inexact,
			second: &tg.MessagesMessages{Messages: messages(13)}, want: []int{13, 31, 32}, wantCalls: []int{0, 31, 13}},
		{name: "error after short nonterminal page", threadID: 719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(32, 31)},
			err: pageErr, wantCalls: []int{0, 31}},
		{name: "nonadvancing page", threadID: 719, first: &tg.MessagesMessages{Messages: messages(32, 31)},
			second: &tg.MessagesMessages{Messages: messages(32, 31)}, errText: "did not advance past offset 31", wantCalls: []int{0, 31}},
		{name: "not modified without a request hash", threadID: 719, first: &tg.MessagesMessagesNotModified{Count: 3},
			errText: "unexpected getReplies response", wantCalls: []int{0}},
		{name: "empty thread 783", threadID: 783, first: &tg.MessagesMessages{}, wantCalls: []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange.
			var offsets []int
			c := auditClient(t, func(request bin.Encoder) (tg.MessagesMessagesClass, error) {
				req := request.(*tg.MessagesGetRepliesRequest)
				offsets = append(offsets, req.OffsetID)
				if req.MsgID != tc.threadID || req.Limit != historyBatchSize {
					t.Fatalf("unexpected replies request: %+v", req)
				}
				switch req.OffsetID {
				case 0:
					return tc.first, nil
				case 31:
					if tc.second == nil && tc.err == nil {
						t.Fatalf("unexpected second request at offset %d", req.OffsetID)
					}
					return tc.second, tc.err
				case 13:
					return &tg.MessagesMessages{}, nil
				default:
					t.Fatalf("unexpected offset %d", req.OffsetID)
					return nil, nil
				}
			})

			// Act.
			comments, err := c.GetComments(t.Context(), auditChannelID, tc.threadID)

			// Assert.
			var ids []int
			for _, comment := range comments {
				ids = append(ids, comment.MessageID)
			}
			matchingError := errors.Is(err, tc.err)
			if tc.errText != "" {
				matchingError = err != nil && strings.Contains(err.Error(), tc.errText)
			}
			if !matchingError || !slices.Equal(ids, tc.want) || !slices.Equal(offsets, tc.wantCalls) {
				t.Fatalf("comments %v, offsets %v, error %v; want %v, %v, %v %s", ids, offsets, err, tc.want, tc.wantCalls, tc.err, tc.errText)
			}
		})
	}
}
