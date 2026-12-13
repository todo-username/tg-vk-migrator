package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestTelegramGIFTakesPriorityOverVideo(t *testing.T) {
	doc := &tg.Document{MimeType: "video/mp4", Attributes: []tg.DocumentAttributeClass{
		&tg.DocumentAttributeVideo{}, &tg.DocumentAttributeAnimated{},
	}}

	got := documentType(doc)

	if got != "animation" {
		t.Fatalf("тип Telegram GIF = %s", got)
	}
}

func TestDocumentTypeTGSSticker(t *testing.T) {
	docs := []*tg.Document{
		{MimeType: "application/x-tgsticker"},
		{MimeType: "application/octet-stream", Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: "sticker.TGS"},
		}},
	}

	for _, doc := range docs {
		got := documentType(doc)

		if got != "tgs" {
			t.Errorf("TGS sticker type = %q, want tgs", got)
		}
	}
}

func TestCommentOwnGroupAndChannelHaveNoAuthorPrefix(t *testing.T) {
	for _, peer := range []tg.PeerClass{nil, &tg.PeerChannel{ChannelID: 20}, &tg.PeerChannel{ChannelID: 10}} {
		message := &tg.Message{Message: "Привет", PeerID: &tg.PeerChannel{ChannelID: 20}}
		if peer != nil {
			message.SetFromID(peer)
		}

		reply, ok := convertComment(message, 10, commentAuthorProfiles{})

		if !ok || reply.Author.Name != "" {
			t.Fatalf("неожиданная подпись для комментария от имени чата или канала: %+v", reply.Author)
		}
	}
}

func TestCommentAuthorFromReplyPage(t *testing.T) {
	page := &tg.MessagesChannelMessages{
		Users: []tg.UserClass{&tg.User{
			ID: 40, FirstName: "Иван", LastName: "Петров",
			Usernames: []tg.Username{{Username: "old"}, {Username: "ivan", Active: true}},
		}},
		Chats: []tg.ChatClass{&tg.Channel{ID: 41, Title: "Другой канал", Username: "other"}},
	}
	authors := commentAuthors(page)
	message := &tg.Message{Message: "Привет", PeerID: &tg.PeerChannel{ChannelID: 20}}
	for _, tc := range []struct {
		sender tg.PeerClass
		author CommentAuthor
	}{
		{&tg.PeerUser{UserID: 40}, CommentAuthor{Name: "Иван Петров", Username: "ivan"}},
		{&tg.PeerChannel{ChannelID: 41}, CommentAuthor{Name: "Другой канал", Username: "other"}},
		{&tg.PeerUser{UserID: 42}, CommentAuthor{Name: "Пользователь"}},
	} {
		message.SetFromID(tc.sender)
		reply, ok := convertComment(message, 10, authors)
		if !ok || reply.Author != tc.author {
			t.Fatalf("автор = %+v, ожидалось %+v", reply.Author, tc.author)
		}
	}
}

func TestConvertCommentKeepsDirectParentAndAttachment(t *testing.T) {
	header := &tg.MessageReplyHeader{}
	header.SetReplyToMsgID(8)
	header.SetReplyToTopID(2)
	message := &tg.Message{
		ID:     9,
		PeerID: &tg.PeerChannel{ChannelID: 20},
		Media:  &tg.MessageMediaPhoto{Photo: &tg.Photo{}},
	}
	message.SetReplyTo(header)
	reply, ok := convertComment(message, 10, commentAuthorProfiles{})
	if !ok || reply.ReplyToID != 8 || len(reply.Media) != 1 {
		t.Fatalf("ожидался ответ на сообщение 8 с фото: %+v", reply)
	}

	header.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 30})
	if reply, _ := convertComment(message, 10, commentAuthorProfiles{}); reply.ReplyToID != 0 {
		t.Fatalf("ссылка на другой чат принята за ответ в этой ветке: %+v", reply)
	}
}

func TestConvertCommentWithPhotoAndNoText(t *testing.T) {
	message := &tg.Message{
		ID:     7,
		PeerID: &tg.PeerChannel{ChannelID: 20},
		Media:  &tg.MessageMediaPhoto{Photo: &tg.Photo{}},
	}
	message.SetFromID(&tg.PeerChannel{ChannelID: 20})

	reply, ok := convertComment(message, 10, commentAuthorProfiles{})
	if !ok || reply.Text != "" || len(reply.Media) != 1 || reply.Media[0].Type != "photo" {
		t.Fatalf("ожидался комментарий с фото без подписи, получено %+v", reply)
	}

	message.Media = &tg.MessageMediaDocument{}
	if _, ok := convertComment(message, 10, commentAuthorProfiles{}); ok {
		t.Fatal("принят комментарий без текста с неподдерживаемым вложением")
	}
}

func TestConvertCommentWithDocumentAndNoText(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		attributes []tg.DocumentAttributeClass
	}{
		{kind: "video", attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}},
		{kind: "audio", attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{}}},
		{kind: "document"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			message := &tg.Message{
				ID:     7,
				PeerID: &tg.PeerChannel{ChannelID: 20},
				Media:  &tg.MessageMediaDocument{Document: &tg.Document{Attributes: tc.attributes}},
			}
			message.SetFromID(&tg.PeerChannel{ChannelID: 20})

			reply, ok := convertComment(message, 10, commentAuthorProfiles{})

			if !ok || len(reply.Media) != 1 || reply.Media[0].Type != tc.kind {
				t.Fatalf("ожидался комментарий с вложением %s, получено %+v", tc.kind, reply)
			}
		})
	}
}

func TestConvertCommentWithPoll(t *testing.T) {
	message := &tg.Message{
		Media: &tg.MessageMediaPoll{Poll: tg.Poll{Question: tg.TextWithEntities{Text: "Чай?"}}},
	}
	message.SetFromID(&tg.PeerUser{UserID: 30})

	reply, ok := convertComment(message, 10, commentAuthorProfiles{})

	if !ok || reply.Poll == nil || reply.Poll.Question != "Чай?" {
		t.Fatalf("ожидался комментарий с опросом, получено %+v", reply)
	}
}

func TestConvertMessagesWithPoll(t *testing.T) {
	client := &Client{}
	resp := &tg.MessagesMessages{
		Messages: []tg.MessageClass{
			&tg.Message{
				ID:      1,
				Message: "Голосование",
				Media: &tg.MessageMediaPoll{
					Poll: tg.Poll{
						Question: tg.TextWithEntities{
							Text: "Вы любите Go?",
						},
						Answers: []tg.PollAnswerClass{
							&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Да"}},
							&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Нет"}},
						},
						MultipleChoice:   false,
						PublicVoters:     false,
						RevotingDisabled: true,
					},
				},
			},
		},
	}

	messages := client.convertMessages(resp)

	if len(messages) != 1 {
		t.Fatalf("ожидалось 1 сообщение, получено %d", len(messages))
	}
	msg := messages[0]
	if msg.MessageID != 1 {
		t.Fatalf("некорректный MessageID: %d", msg.MessageID)
	}
	if msg.Poll == nil {
		t.Fatal("опрос не был извлечён")
	}
	if msg.Poll.Question != "Вы любите Go?" {
		t.Fatalf("некорректный вопрос опроса: %q", msg.Poll.Question)
	}
	if len(msg.Poll.Options) != 2 {
		t.Fatalf("ожидалось 2 варианта ответа, получено %d", len(msg.Poll.Options))
	}
	if msg.Poll.AllowMultiple {
		t.Error("опрос не должен допускать множественный выбор")
	}
	if !msg.Poll.Anonymous {
		t.Error("опрос должен быть анонимным")
	}
	if !msg.Poll.RevotingDisabled {
		t.Error("lost poll revoting restriction")
	}
}

func TestRawChannelID(t *testing.T) {
	cases := map[int64]int64{
		-1004201234501: 4201234501,
		-1001234567890: 1234567890,
		1234567890:     1234567890,
		-123456:        123456,
	}

	for in, want := range cases {
		got := RawChannelID(in)

		if got != want {
			t.Errorf("RawChannelID(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestConvertMessagesMedia(t *testing.T) {
	client := &Client{}
	resp := &tg.MessagesChannelMessages{
		Messages: []tg.MessageClass{
			&tg.MessageService{ID: 1},
			func() *tg.Message {
				m := &tg.Message{ID: 2, Message: "caption", Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 10}}}
				m.SetGroupedID(777)
				m.SetReplies(tg.MessageReplies{Comments: true, Replies: 3})
				return m
			}(),
			&tg.Message{ID: 3, Media: &tg.MessageMediaDocument{Document: &tg.Document{
				ID:         11,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}},
			}}},
			&tg.Message{ID: 4, Media: &tg.MessageMediaDocument{Document: &tg.Document{
				ID:         12,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "a.pdf"}},
			}}},
		},
	}
	wantTypes := []string{"photo", "video", "document"}

	msgs := client.convertMessages(resp)

	if len(msgs) != 3 {
		t.Fatalf("ожидалось 3 сообщения (служебное пропускается), получено %d", len(msgs))
	}
	if msgs[0].GroupedID != 777 || !msgs[0].HasComments() {
		t.Errorf("не извлечены grouped_id/комментарии: %+v", msgs[0])
	}
	for i, want := range wantTypes {
		if len(msgs[i].Media) != 1 || msgs[i].Media[0].Type != want || msgs[i].Media[0].MessageID != msgs[i].MessageID {
			t.Errorf("сообщение %d: ожидалось медиа %q, получено %+v", msgs[i].MessageID, want, msgs[i].Media)
		}
	}
}

func TestPhotoDownloadSizes(t *testing.T) {
	photo := &tg.Photo{Sizes: []tg.PhotoSizeClass{
		&tg.PhotoStrippedSize{Type: "i"},
		&tg.PhotoSize{Type: "m", W: 320, H: 240},
		&tg.PhotoSizeProgressive{Type: "y", W: 1280, H: 960},
		&tg.PhotoSize{Type: "x", W: 800, H: 600},
	}}

	got := photoDownloadSizes(photo)[0].kind

	if got != "y" {
		t.Errorf("photoDownloadSizes first = %q, want y", got)
	}
}

func TestDocumentTypeWebMSticker(t *testing.T) {
	doc := &tg.Document{
		MimeType: "video/webm",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{},
			&tg.DocumentAttributeSticker{},
		},
	}
	ordinary := *doc
	ordinary.Attributes = doc.Attributes[:1]

	stickerType := documentType(doc)
	videoType := documentType(&ordinary)

	if stickerType != "animation" || videoType != "video" {
		t.Fatalf("WebM sticker = %q, ordinary WebM = %q, want animation and video", stickerType, videoType)
	}
}

func TestDocumentTypeStaticSticker(t *testing.T) {
	doc := &tg.Document{
		MimeType:   "image/webp",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}},
	}
	ordinary := &tg.Document{MimeType: doc.MimeType}

	stickerType := documentType(doc)
	ordinaryType := documentType(ordinary)

	if stickerType != "photo" || ordinaryType != "document" {
		t.Fatalf("WebP sticker = %q, ordinary WebP = %q, want photo and document", stickerType, ordinaryType)
	}
}

func TestDocumentTypeUsesTelegramAnimationMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, mime, want string
		attributes       []tg.DocumentAttributeClass
	}{
		{"silent MP4 with GIF in filename", "video/mp4", "video", []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: "clip.gif.mp4"}, &tg.DocumentAttributeVideo{Nosound: true},
		}},
		{"round MP4", "video/mp4", "video", []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{RoundMessage: true}}},
		{"ordinary WebM", "video/webm", "video", []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}},
		{"WebM sticker", "video/webm", "animation", []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}}},
		{"static WebP sticker", "image/webp", "photo", []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := &tg.Document{MimeType: tc.mime, Attributes: tc.attributes}

			got := documentType(doc)

			if got != tc.want {
				t.Errorf("document type = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConvertPollDeadline(t *testing.T) {
	const created = 1800000000
	for _, tc := range []struct {
		name         string
		date, period int
		want         int64
	}{
		{name: "unlimited"},
		{name: "relative", period: 120, want: created + 120},
		{name: "absolute takes precedence", date: created + 60, period: 120, want: created + 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var poll tg.Poll
			if tc.period > 0 {
				poll.SetClosePeriod(tc.period)
			}
			if tc.date > 0 {
				poll.SetCloseDate(tc.date)
			}

			message := convertMessage(&tg.Message{Date: created, Media: &tg.MessageMediaPoll{Poll: poll}})

			if message.Poll == nil || message.Poll.EndDate != tc.want {
				t.Fatalf("poll = %+v, want end date %d", message.Poll, tc.want)
			}
		})
	}
}

func TestConvertMessageKeepsDistinctPreviewURL(t *testing.T) {
	const caption = "Сравнение: https://example.test/longer"
	const previewURL = "https://example.test/long"
	message := &tg.Message{Message: caption, Media: &tg.MessageMediaWebPage{
		Webpage: &tg.WebPage{URL: previewURL}, Manual: true,
	}}

	got := convertMessage(message)

	if got.Text != caption+"\n"+previewURL || got.PreviewURL != previewURL {
		t.Fatalf("text = %q, want both URLs", got.Text)
	}
}

func TestConvertMessageDoesNotRepeatExistingPreviewURL(t *testing.T) {
	const link = "https://example.test/a_(b)"
	const caption = "Ссылка (" + link + ")."
	message := &tg.Message{Message: caption, Media: &tg.MessageMediaWebPage{Webpage: &tg.WebPage{URL: link}}}

	got := convertMessage(message)

	if got.Text != caption || got.PreviewURL != "" {
		t.Fatalf("automatic preview modified the text or became explicit: %+v", got)
	}
}

func TestCommentModeSenderUsesExplicitChannelPeer(t *testing.T) {
	for _, tc := range []struct {
		name string
		from tg.PeerClass
		want int64
	}{
		{"discussion", &tg.PeerChannel{ChannelID: -1000000000020}, 20},
		{"foreign channel", &tg.PeerChannel{ChannelID: 21}, 21},
		{"source channel", &tg.PeerChannel{ChannelID: 10}, 10},
		{"user", &tg.PeerUser{UserID: 20}, 0},
		{"chat", &tg.PeerChat{ChatID: 20}, 0},
		{"absent", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := &tg.Message{Message: "текст", PeerID: &tg.PeerChannel{ChannelID: 20}}
			if tc.from != nil {
				msg.SetFromID(tc.from)
			}

			comment, ok := convertComment(msg, 10, commentAuthorProfiles{})

			if !ok || comment.SenderChannelID != tc.want || comment.DiscussionID != 20 {
				t.Fatalf("отправитель %d, чат %d, ожидался отправитель %d", comment.SenderChannelID, comment.DiscussionID, tc.want)
			}
		})
	}
}
