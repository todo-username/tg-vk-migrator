package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestTelegramTextSpoilerKeepsTheExactFragment(t *testing.T) {
	message := &tg.Message{Message: "🎬 тайна и слово 😀", Entities: []tg.MessageEntityClass{
		&tg.MessageEntitySpoiler{Offset: 3, Length: 5},
		&tg.MessageEntityBold{Offset: 3, Length: 5},
		&tg.MessageEntitySpoiler{Offset: 11, Length: 5},
		&tg.MessageEntityCustomEmoji{Offset: 17, Length: 2, DocumentID: 456},
	}}

	got := convertMessage(message)

	if want := "🎬 тайна и слово 😀"; got.Text != want || len(got.Media) != 0 {
		t.Fatalf("message = %+v, want text %q and no emoji attachment", got, want)
	}
}

func TestRichTextSpoilerAndPlainFormatting(t *testing.T) {
	text := &tg.TextConcat{Texts: []tg.RichTextClass{
		&tg.TextBold{Text: &tg.TextPlain{Text: "H"}},
		&tg.TextSubscript{Text: &tg.TextPlain{Text: "2"}},
		&tg.TextSpoiler{Text: &tg.TextSuperscript{Text: &tg.TextPlain{Text: "секрет"}}},
		&tg.TextCustomEmoji{Alt: "😀"},
	}}

	got := renderRichText(text)

	if want := "H2секрет😀"; got != want {
		t.Fatalf("rich text = %q, want %q", got, want)
	}
}

func TestConvertMessageKeepsInstantViewSourceURL(t *testing.T) {
	const source = "https://example.test/instant-view"
	preview := &tg.WebPage{URL: source, CachedPage: tg.Page{
		Blocks: []tg.PageBlockClass{&tg.PageBlockTitle{Text: &tg.TextPlain{Text: "metadata only"}}},
	}}
	message := &tg.Message{Message: "Подпись", Media: &tg.MessageMediaWebPage{Manual: true, Webpage: preview}}

	got := convertMessage(message)

	if got.Text != "Подпись\n"+source || got.PreviewURL != source || len(got.Media) != 0 {
		t.Fatalf("Instant View conversion = %+v", got)
	}
}

func TestConvertMessageKeepsSpoilerMediaAsAttachments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		media tg.MessageMediaClass
		kind  string
	}{
		{name: "photo", media: &tg.MessageMediaPhoto{Spoiler: true, Photo: &tg.Photo{ID: 1}}, kind: "photo"},
		{name: "video", media: &tg.MessageMediaDocument{Spoiler: true, Document: &tg.Document{
			ID: 2, MimeType: "video/mp4", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}},
		}}, kind: "video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &tg.Message{ID: 23, Message: "Подпись", Media: tc.media}

			got := convertMessage(source)

			if got.Text != "Подпись" || len(got.Media) != 1 || got.Media[0] != (Media{MessageID: 23, Type: tc.kind}) {
				t.Fatalf("spoiler attachment = %+v", got)
			}
		})
	}
}

func TestConvertQuizKeepsAnswerOrderWithoutSolution(t *testing.T) {
	message := &tg.Message{Media: &tg.MessageMediaPoll{
		Poll: tg.Poll{Quiz: true, ShuffleAnswers: true, CountriesISO2: []string{"RU"},
			Question: tg.TextWithEntities{Text: "Вопрос"},
			Answers: []tg.PollAnswerClass{
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Б"}},
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "А"}},
			}},
		Results: tg.PollResults{Solution: "Правильный вариант: А"},
	}}

	got := convertMessage(message)

	if got.Poll == nil || !got.Poll.Quiz || got.Poll.Question != "Вопрос" ||
		len(got.Poll.Options) != 2 || got.Poll.Options[0] != "Б" || got.Poll.Options[1] != "А" || got.Text != "" {
		t.Fatalf("quiz = %+v, text = %q", got.Poll, got.Text)
	}
}
