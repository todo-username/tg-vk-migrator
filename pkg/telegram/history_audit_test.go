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

const auditChannelID = 1800123401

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
	// Сохранённая граница истории находится внутри альбома.
	const group = 13000000000000105
	const caption = "Подпись фотоальбома"
	var album []tg.MessageClass
	for id := 6572; id >= 6563; id-- {
		msg := &tg.Message{ID: id}
		msg.SetGroupedID(group)
		if id == 6571 {
			msg.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{MimeType: "video/mp4", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}}})
		} else {
			msg.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(id)}})
		}
		if id == 6563 {
			msg.Message = caption
		}
		album = append(album, msg)
	}
	var offsets []int
	c := auditClient(t, func(request bin.Encoder) (tg.MessagesMessagesClass, error) {
		req := request.(*tg.MessagesGetHistoryRequest)
		offsets = append(offsets, req.OffsetID)
		if req.MinID != 6562 {
			t.Fatalf("MinID = %d, want 6562", req.MinID)
		}
		switch req.OffsetID {
		case 0:
			return &tg.MessagesChannelMessages{Messages: album[:1]}, nil
		case 6572:
			return &tg.MessagesChannelMessages{Messages: album[1:]}, nil
		default:
			t.Fatalf("unexpected offset %d", req.OffsetID)
			return nil, nil
		}
	})

	messages, err := c.GetChannelHistory(t.Context(), auditChannelID, 6562)

	if err != nil || len(messages) != 10 || !slices.Equal(offsets, []int{0, 6572}) {
		t.Fatalf("history: %d messages, offsets %v, error %v", len(messages), offsets, err)
	}
	for i, msg := range messages {
		wantType := "photo"
		if msg.MessageID == 6571 {
			wantType = "video"
		}
		if msg.MessageID != 6563+i || msg.GroupedID != group || len(msg.Media) != 1 || msg.Media[0].Type != wantType {
			t.Fatalf("history message %d: %+v", i, msg)
		}
	}
	if messages[0].Text != caption {
		t.Fatalf("album caption: %q", messages[0].Text)
	}
}

func TestAuditCommentThreadsPerMessage(t *testing.T) {
	// Маркеры есть только у двух веток. Для одной подтверждено отсутствие ответов.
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
				case 1719:
					msg.SetReplies(tg.MessageReplies{Comments: true, Replies: 3, MaxID: 132, ChannelID: 1800123402})
				case 1783:
					msg.SetReplies(tg.MessageReplies{Comments: true, ChannelID: 1800123402})
				}
				rows = append(rows, msg)
			}
			return &tg.MessagesChannelMessages{Messages: rows}, nil
		})

		threads, err := c.GetCommentThreads(t.Context(), auditChannelID, []int{103, 104, 111, 1718, 1719, 1720, 1728, 1783, 3056, 4884, 4885})

		if lookupErr != nil {
			if !errors.Is(err, lookupErr) || threads != nil {
				t.Fatalf("lookup returned %v, %v", threads, err)
			}
		} else if err != nil || len(threads) != 2 ||
			threads[1719] != (CommentThread{MessageID: 1719, ReplyCount: 3, LastReplyID: 132}) ||
			threads[1783] != (CommentThread{MessageID: 1783}) {
			t.Fatalf("threads = %v, error = %v", threads, err)
		}
	}
}

func TestAuditGetCommentsPagination(t *testing.T) {
	pageErr := errors.New("getReplies failed")
	// В снимке нет ветки с двумя непустыми страницами.
	// Моделируем альтернативную разбивку ответов существующей ветки на страницы.
	messages := func(ids ...int) []tg.MessageClass {
		var rows []tg.MessageClass
		for _, id := range ids {
			rows = append(rows, &tg.Message{ID: id, Message: "Комментарий", PeerID: &tg.PeerChannel{ChannelID: 1800123402}})
		}
		return rows
	}
	inexact := &tg.MessagesChannelMessages{Count: 2, Messages: messages(132, 131)}
	inexact.SetInexact(true)
	fullPageIDs := make([]int, historyBatchSize)
	wantFull := []int{113}
	for i := range fullPageIDs {
		fullPageIDs[i] = 131 + len(fullPageIDs) - 1 - i
		wantFull = append(wantFull, 131+i)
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
		{name: "recorded thread 1719", threadID: 1719, first: &tg.MessagesMessages{Messages: messages(132, 131, 113)},
			want: []int{113, 131, 132}, wantCalls: []int{0, 113}},
		{name: "short complete page with exact count", threadID: 1719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(132, 131, 113)},
			want: []int{113, 131, 132}, wantCalls: []int{0}},
		{name: "full complete page with exact count", threadID: 1719,
			first: &tg.MessagesChannelMessages{Count: len(fullPageIDs), Messages: messages(fullPageIDs...)},
			want:  wantFull[1:], wantCalls: []int{0}},
		{name: "full page followed by an overlapping short page", threadID: 1719,
			first:  &tg.MessagesChannelMessages{Count: len(wantFull), Messages: messages(fullPageIDs...)},
			second: &tg.MessagesChannelMessages{Count: len(wantFull), Messages: messages(131, 113)},
			want:   wantFull, wantCalls: []int{0, 131}},
		{name: "short nonterminal page with overlap", threadID: 1719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(132, 131)},
			second: &tg.MessagesChannelMessages{Count: 3, Messages: messages(131, 113)}, want: []int{113, 131, 132}, wantCalls: []int{0, 131}},
		{name: "exact count changes between pages", threadID: 1719, first: &tg.MessagesChannelMessages{Count: 4, Messages: messages(132, 131)},
			second: &tg.MessagesChannelMessages{Count: 3, Messages: messages(113)}, want: []int{113, 131, 132}, wantCalls: []int{0, 131, 113}},
		{name: "short page with inexact count", threadID: 1719, first: inexact,
			second: &tg.MessagesMessages{Messages: messages(113)}, want: []int{113, 131, 132}, wantCalls: []int{0, 131, 113}},
		{name: "error after short nonterminal page", threadID: 1719, first: &tg.MessagesChannelMessages{Count: 3, Messages: messages(132, 131)},
			err: pageErr, wantCalls: []int{0, 131}},
		{name: "nonadvancing page", threadID: 1719, first: &tg.MessagesMessages{Messages: messages(132, 131)},
			second: &tg.MessagesMessages{Messages: messages(132, 131)}, errText: "did not advance past offset 131", wantCalls: []int{0, 131}},
		{name: "not modified without a request hash", threadID: 1719, first: &tg.MessagesMessagesNotModified{Count: 3},
			errText: "unexpected getReplies response", wantCalls: []int{0}},
		{name: "empty thread 1783", threadID: 1783, first: &tg.MessagesMessages{}, wantCalls: []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				case 131:
					if tc.second == nil && tc.err == nil {
						t.Fatalf("unexpected second request at offset %d", req.OffsetID)
					}
					return tc.second, tc.err
				case 113:
					return &tg.MessagesMessages{}, nil
				default:
					t.Fatalf("unexpected offset %d", req.OffsetID)
					return nil, nil
				}
			})

			comments, err := c.GetComments(t.Context(), auditChannelID, tc.threadID)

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

func TestDiscussionCommentModePinsAttachmentSenderAndPeer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		peer     int64
		sender   tg.PeerClass
		admitted bool
	}{
		{"original", 20, &tg.PeerChannel{ChannelID: 20}, true},
		{"reused message ID", 30, &tg.PeerChannel{ChannelID: 30}, false},
		{"foreign sender", 20, &tg.PeerChannel{ChannelID: 30}, false},
		{"implicit group sender", 20, nil, true},
		{"implicit foreign sender", 30, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := &tg.Message{ID: 42, PeerID: &tg.PeerChannel{ChannelID: tc.peer}}
			if tc.sender != nil {
				message.SetFromID(tc.sender)
			}
			client := auditClient(t, func(bin.Encoder) (tg.MessagesMessagesClass, error) {
				return &tg.MessagesMessages{Messages: []tg.MessageClass{message}}, nil
			})
			ctx := WithCommentSenderChannel(t.Context(), 20)

			got, err := client.getCommentMessage(ctx, auditChannelID, 10, 42)

			if tc.admitted && (err != nil || got != message) || !tc.admitted && (err == nil || got != nil) {
				t.Fatalf("допуск %t, сообщение %v, ошибка %v", tc.admitted, got, err)
			}
		})
	}
}

func TestDiscussionCommentModeChecksSourceChannelAttachmentInLinkedChat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chat   int64
		sender int64
		want   bool
	}{
		{"исходный канал в привязанной группе", 20, auditChannelID, true},
		{"тот же автор в другой группе", 30, auditChannelID, false},
		{"тот же автор в исходном канале", auditChannelID, auditChannelID, false},
		{"сторонний канал в привязанной группе", 20, 30, false},
		{"другой разрешённый автор", 20, 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := &tg.Message{ID: 42, PeerID: &tg.PeerChannel{ChannelID: tc.chat}}
			message.SetFromID(&tg.PeerChannel{ChannelID: tc.sender})
			message.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1}})
			client := auditClient(t, nil)
			client.setState(tg.NewClient(telegramclient.InvokeFunc(func(_ context.Context, req bin.Encoder, dst bin.Decoder) error {
				switch req := req.(type) {
				case *tg.ChannelsGetFullChannelRequest:
					full := &tg.ChannelFull{ID: auditChannelID}
					full.SetLinkedChatID(20)
					*dst.(*tg.MessagesChatFull) = tg.MessagesChatFull{
						FullChat: full, Chats: []tg.ChatClass{&tg.Channel{ID: auditChannelID, Broadcast: true}},
					}
				case *tg.MessagesGetRepliesRequest:
					if req.MsgID != 10 {
						t.Fatalf("запрошена другая ветка: %d", req.MsgID)
					}
					dst.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{message}}
				default:
					t.Fatalf("неожиданный запрос %T", req)
				}
				return nil
			})), nil)
			ctx := WithCommentSenderChannel(t.Context(), auditChannelID)
			visited := false

			err := client.VisitCommentAttachments(ctx, auditChannelID, 10, 42, 1, 0, func(func() (*DownloadedFile, error)) error {
				visited = true
				return nil
			})

			if visited != tc.want || (err == nil) != tc.want {
				t.Fatalf("допуск %t, посещение вложения %t, ошибка %v", tc.want, visited, err)
			}
		})
	}
}

func TestGetCommentsNamesSourceAndLinkedDiscussionByID(t *testing.T) {
	for _, tc := range []struct {
		chat, want string
		linked     int64
	}{
		{"Test Group", "Test Group чат", 20},
		{"Test Group ЧаТ", "Test Group ЧаТ", 21},
		{"Test Channel", "Test Channel чат", 22},
		{"Test Чат-чат", "Test Чат-чат", 23},
	} {
		t.Run(tc.chat, func(t *testing.T) {
			var calls int
			client := auditClient(t, func(request bin.Encoder) (tg.MessagesMessagesClass, error) {
				calls++
				switch request.(type) {
				case *tg.ChannelsGetMessagesRequest:
					post := &tg.Message{ID: 1}
					replies := tg.MessageReplies{Comments: true}
					replies.SetChannelID(tc.linked)
					post.SetReplies(replies)

					return &tg.MessagesMessages{Messages: []tg.MessageClass{post}}, nil
				case *tg.MessagesGetRepliesRequest:
					senders := []tg.PeerClass{nil, &tg.PeerChannel{ChannelID: auditChannelID},
						&tg.PeerChannel{ChannelID: 47}, &tg.PeerUser{UserID: 51}, &tg.PeerUser{UserID: 52}, &tg.PeerUser{UserID: 53}}
					page := &tg.MessagesChannelMessages{Count: len(senders),
						Chats: []tg.ChatClass{&tg.Channel{ID: auditChannelID, Title: "Test Channel"},
							&tg.Channel{ID: tc.linked, Title: tc.chat}, &tg.Channel{ID: 47, Title: "Test Other Group", Username: "example_other"}},
						Users: []tg.UserClass{&tg.User{ID: 51, FirstName: "Test User", Username: "example_user"},
							&tg.User{ID: 52, FirstName: "Test Guest"}, &tg.User{ID: 53, Bot: true, FirstName: "Test Bot", Username: "example_bot"}},
					}
					for i, sender := range senders {
						msg := &tg.Message{ID: i + 2, Message: "Test", PeerID: &tg.PeerChannel{ChannelID: tc.linked}}
						if sender != nil {
							msg.SetFromID(sender)
						}
						page.Messages = append(page.Messages, msg)
					}

					return page, nil
				default:
					t.Fatalf("лишний запрос %T", request)

					return nil, nil
				}
			})
			if _, err := client.GetCommentThreads(t.Context(), auditChannelID, []int{1}); err != nil {
				t.Fatal(err)
			}

			got, err := client.GetComments(t.Context(), auditChannelID, 1)

			want := []CommentAuthor{{Name: tc.want}, {Name: "Test Channel"}, {"Test Other Group", "example_other"},
				{"Test User", "example_user"}, {Name: "Test Guest"}, {"Test Bot", "example_bot"}}
			var authors []CommentAuthor
			for _, reply := range got {
				authors = append(authors, reply.Author)
			}
			if err != nil || calls != 2 || !slices.Equal(authors, want) {
				t.Fatalf("авторы %+v, ожидались %+v, запросов %d, ошибка %v", authors, want, calls, err)
			}
		})
	}
}
