package telegram

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"
)

const spoilerOpen = "[Спойлер: "

// renderText preserves Telegram's text entities as readable plain text for VK.
func renderText(text string, entities []tg.MessageEntityClass) string {
	if len(entities) == 0 {
		return text
	}
	type insertion struct {
		at, other int
		order     int
		open      bool
		link      bool
		text      string
	}
	offsets := map[int]int{0: 0}
	units := 0
	for offset, character := range text {
		offsets[units] = offset
		units += utf16.RuneLen(character)
	}
	offsets[units] = len(text)

	var insertions []insertion
	for order, entity := range entities {
		start, validStart := offsets[entity.GetOffset()]
		end, validEnd := offsets[entity.GetOffset()+entity.GetLength()]
		if !validStart || !validEnd || end <= start {
			continue
		}
		prefix, suffix := textMarkers(entity, text[start:end])
		if prefix != "" {
			insertions = append(insertions, insertion{at: start, other: end, order: order, open: true, text: prefix})
		}
		if suffix != "" {
			_, link := entity.(*tg.MessageEntityTextURL)
			insertions = append(insertions, insertion{at: end, other: start, order: order, link: link, text: suffix})
		}
	}
	slices.SortStableFunc(insertions, func(a, b insertion) int {
		if a.at != b.at {
			return a.at - b.at
		}
		if a.open != b.open {
			if a.open {
				return 1
			}
			return -1
		}
		if a.link != b.link {
			if a.link {
				return 1
			}
			return -1
		}
		if a.other != b.other {
			return b.other - a.other
		}
		if a.open {
			return a.order - b.order
		}
		return b.order - a.order
	})

	var rendered strings.Builder
	position := 0
	for _, insert := range insertions {
		rendered.WriteString(text[position:insert.at])
		rendered.WriteString(insert.text)
		position = insert.at
	}
	rendered.WriteString(text[position:])
	return rendered.String()
}

func textMarkers(entity tg.MessageEntityClass, text string) (string, string) {
	switch value := entity.(type) {
	case *tg.MessageEntitySpoiler:
		return spoilerOpen, "]"
	case *tg.MessageEntityTextURL:
		if value.URL != "" && value.URL != text {
			return "", " (" + value.URL + ")"
		}
	case *tg.MessageEntityBlockquote:
		return "\n> ", "\n"
	}
	return "", ""
}

var webURL = regexp.MustCompile(`(?i)https?://[^\s<>\[\]{}"«»“”]+`)

func containsWebURL(text, target string) bool {
	for _, raw := range webURL.FindAllString(text, -1) {
		if suffix, ok := strings.CutPrefix(raw, target); ok && target != "" && strings.Trim(suffix, ".,!?;:…)") == "" {
			return true
		}
	}
	return false
}
