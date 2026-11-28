package telegram

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
)

type richAttachment struct {
	id    int64
	photo bool
}

type richContent struct {
	attachments []richAttachment
	carousel    bool
}

func (c *richContent) blocks(blocks []tg.PageBlockClass, separator string) string {
	text := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if value := strings.TrimSpace(c.block(block)); value != "" {
			text = append(text, value)
		}
	}
	return strings.Join(text, separator)
}

func (c *richContent) block(block tg.PageBlockClass) string {
	switch value := block.(type) {
	case *tg.PageBlockPhoto:
		c.attachments = append(c.attachments, richAttachment{id: value.PhotoID, photo: true})
		return textWithURL(richCaption(value.Caption), value.URL)
	case *tg.PageBlockVideo:
		c.attachments = append(c.attachments, richAttachment{id: value.VideoID})
		return richCaption(value.Caption)
	case *tg.PageBlockAudio:
		c.attachments = append(c.attachments, richAttachment{id: value.AudioID})
		return richCaption(value.Caption)
	case *tg.PageBlockDocument:
		c.attachments = append(c.attachments, richAttachment{id: value.DocumentID})
		return richCaption(value.Caption)
	case *tg.PageBlockSlideshow:
		c.carousel = true
		return joinText(c.blocks(value.Items, "\n"), richCaption(value.Caption))
	case *tg.PageBlockCollage:
		return joinText(c.blocks(value.Items, "\n"), richCaption(value.Caption))
	case *tg.PageBlockCover:
		return c.block(value.Cover)
	case *tg.PageBlockDetails:
		return joinText(renderRichText(value.Title), c.blocks(value.Blocks, "\n"))
	case *tg.PageBlockPreformatted:
		return renderRichText(value.Text)
	case *tg.PageBlockBlockquote:
		return quoteText(joinText(renderRichText(value.Text), renderRichText(value.Caption)))
	case *tg.PageBlockBlockquoteBlocks:
		return quoteText(joinText(c.blocks(value.Blocks, "\n"), renderRichText(value.Caption)))
	case *tg.PageBlockButtonRow:
		var buttons []string
		for _, button := range value.Buttons {
			buttons = append(buttons, renderRichButton(button.Text, button.Type))
		}
		return joinText(buttons...)
	case *tg.PageBlockDivider:
		return "—"
	case *tg.PageBlockEmbed:
		return textWithURL(richCaption(value.Caption), value.URL)
	case *tg.PageBlockEmbedPost:
		return joinText(c.blocks(value.Blocks, "\n"), textWithURL(richCaption(value.Caption), value.URL))
	case *tg.PageBlockMath:
		return value.Source
	case *tg.PageBlockList:
		var lines []string
		for _, item := range value.Items {
			switch item := item.(type) {
			case *tg.PageListItemText:
				lines = append(lines, listMarker(item.Checkbox, item.Checked)+renderRichText(item.Text))
			case *tg.PageListItemBlocks:
				lines = append(lines, listMarker(item.Checkbox, item.Checked)+c.blocks(item.Blocks, "\n"))
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockOrderedList:
		var lines []string
		for i, item := range value.Items {
			number := strconv.Itoa(i+max(1, value.Start)) + ". "
			switch item := item.(type) {
			case *tg.PageListOrderedItemText:
				lines = append(lines, number+renderRichText(item.Text))
			case *tg.PageListOrderedItemBlocks:
				lines = append(lines, number+c.blocks(item.Blocks, "\n"))
			}
		}
		return strings.Join(lines, "\n")
	case *tg.PageBlockTable:
		lines := []string{renderRichText(value.Title)}
		for _, row := range value.Rows {
			var cells []string
			for _, cell := range row.Cells {
				cells = append(cells, renderRichText(cell.Text))
			}
			lines = append(lines, strings.Join(cells, " | "))
		}
		return joinText(lines...)
	case interface{ GetText() tg.RichTextClass }:
		return renderRichText(value.GetText())
	default:
		return ""
	}
}

func listMarker(checkbox, checked bool) string {
	if !checkbox {
		return "• "
	}
	if checked {
		return "☑ "
	}
	return "☐ "
}

func richCaption(caption tg.PageCaption) string {
	return joinText(renderRichText(caption.Text), renderRichText(caption.Credit))
}

func quoteText(text string) string {
	if text == "" {
		return ""
	}
	return "> " + strings.ReplaceAll(text, "\n", "\n> ")
}

func joinText(parts ...string) string {
	var result []string
	for _, part := range parts {
		if part != "" {
			result = append(result, part)
		}
	}
	return strings.Join(result, "\n")
}

func textWithURL(label, link string) string {
	switch {
	case link == "", link == label:
		return label
	case label == "":
		return link
	default:
		return label + " (" + link + ")"
	}
}

func renderRichText(text tg.RichTextClass) string {
	switch value := text.(type) {
	case *tg.TextPlain:
		return value.Text
	case *tg.TextConcat:
		var result strings.Builder
		for _, part := range value.Texts {
			result.WriteString(renderRichText(part))
		}
		return result.String()
	case *tg.TextURL:
		return textWithURL(renderRichText(value.Text), value.URL)
	case *tg.TextEmail:
		return textWithURL(renderRichText(value.Text), value.Email)
	case *tg.TextPhone:
		return textWithURL(renderRichText(value.Text), value.Phone)
	case *tg.TextMath:
		return value.Source
	case *tg.TextCustomEmoji:
		return value.Alt
	case *tg.TextButton:
		return renderRichButton(value.Text, value.Type)
	case interface{ GetText() tg.RichTextClass }:
		content := renderRichText(value.GetText())
		if content == "" {
			return ""
		}
		switch value.(type) {
		case *tg.TextSubscript:
			return "_(" + content + ")"
		case *tg.TextSuperscript:
			return "^(" + content + ")"
		}
		return content
	default:
		return ""
	}
}

func renderRichButton(text tg.RichTextClass, kind tg.InlineButtonTypeClass) string {
	label := renderRichText(text)
	if link, ok := kind.(*tg.InlineButtonTypeURL); ok {
		return textWithURL(label, link.URL)
	}
	return label
}

func (attachment richAttachment) telegramMedia(rich tg.RichMessage) tg.MessageMediaClass {
	if attachment.photo {
		for _, raw := range rich.Photos {
			if photo, ok := raw.(*tg.Photo); ok && photo.ID == attachment.id {
				return &tg.MessageMediaPhoto{Photo: photo}
			}
		}
		return nil
	}
	for _, raw := range rich.Documents {
		if doc, ok := raw.(*tg.Document); ok && doc.ID == attachment.id {
			return &tg.MessageMediaDocument{Document: doc}
		}
	}
	return nil
}

func messageMediaAt(msg *tg.Message, index int) (tg.MessageMediaClass, error) {
	if index == 0 {
		return msg.Media, nil
	}
	rich, ok := msg.GetRichMessage()
	if !ok {
		return nil, fmt.Errorf("message %d has no rich media", msg.ID)
	}
	var content richContent
	content.blocks(rich.Blocks, "\n")
	if index < 1 || index > len(content.attachments) {
		return nil, fmt.Errorf("message %d has no attachment at position %d", msg.ID, index)
	}
	media := content.attachments[index-1].telegramMedia(rich)
	if media == nil {
		return nil, fmt.Errorf("message %d attachment %d has no downloadable media", msg.ID, index)
	}
	return media, nil
}
