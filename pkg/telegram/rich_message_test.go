package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestConvertRichCarouselAndGrid(t *testing.T) {
	photos := []tg.PhotoClass{&tg.Photo{ID: 2}, &tg.Photo{ID: 1}}
	items := []tg.PageBlockClass{&tg.PageBlockPhoto{PhotoID: 1}, &tg.PageBlockPhoto{PhotoID: 2}}
	caption := tg.PageCaption{Text: &tg.TextURL{
		Text: &tg.TextBold{Text: &tg.TextPlain{Text: "сюда"}},
		URL:  "https://t.me/fixture_channel/91",
	}}
	for _, tc := range []struct {
		name     string
		carousel bool
		block    tg.PageBlockClass
	}{
		{name: "carousel", carousel: true, block: &tg.PageBlockSlideshow{Items: items, Caption: caption}},
		{name: "grid", block: &tg.PageBlockCollage{Items: items, Caption: caption}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := &tg.Message{ID: 81}
			raw.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{tc.block}, Photos: photos})
			msg := convertMessage(raw)
			if msg.Carousel != tc.carousel || len(msg.Media) != 2 || msg.Text != "сюда (https://t.me/fixture_channel/91)" {
				t.Fatalf("converted message = %+v", msg)
			}
			for i, item := range msg.Media {
				if item.Index != i+1 || item.Type != "photo" || item.MessageID != 81 {
					t.Fatalf("media %d = %+v", i, item)
				}
				data, err := messageMediaAt(raw, item.Index)
				if err != nil {
					t.Fatal(err)
				}
				if got := data.(*tg.MessageMediaPhoto).Photo.(*tg.Photo).ID; got != int64(i+1) {
					t.Fatalf("photo ID = %d, want %d", got, i+1)
				}
			}
		})
	}
}

func TestRenderTextUTF16LinkAndFormatting(t *testing.T) {
	entities := []tg.MessageEntityClass{
		&tg.MessageEntityTextURL{Offset: 3, Length: 4, URL: "https://t.me/fixture_channel/91"},
		&tg.MessageEntityBold{Offset: 3, Length: 4},
		&tg.MessageEntityItalic{Offset: 3, Length: 4},
		&tg.MessageEntityUnderline{Offset: 8, Length: 3},
		&tg.MessageEntityStrike{Offset: 1, Length: 4}, // Смещение UTF-16 внутри эмодзи.
	}
	if got, want := renderText("😀 сюда ещё", entities), "😀 сюда (https://t.me/fixture_channel/91) ещё"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestRenderTextPreservesExternalLinkTargetForMigrator(t *testing.T) {
	const target = "https://t.me/s/fixture_public_art/123?single#track"
	entities := []tg.MessageEntityClass{
		&tg.MessageEntityTextURL{Offset: 3, Length: 7, URL: target},
	}

	got := renderText("🎵 Слушать!", entities)

	if want := "🎵 Слушать (" + target + ")!"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestRenderTextExpandsPrivateAndVKAnchorsUsingUTF16(t *testing.T) {
	const private = "https://t.me/c/123/45"
	const vk = "https://vk.ru/wall-12_34"
	const text = "🎬 ранее и здесь " + private
	entities := []tg.MessageEntityClass{
		&tg.MessageEntityTextURL{Offset: 3, Length: 5, URL: private},
		&tg.MessageEntityTextURL{Offset: 11, Length: 5, URL: vk},
		&tg.MessageEntityTextURL{Offset: 17, Length: len(private), URL: private},
	}

	got := renderText(text, entities)

	if want := "🎬 ранее (" + private + ") и здесь (" + vk + ") " + private; got != want {
		t.Fatalf("текст %q, ожидался %q", got, want)
	}
}
