package vk

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

var vkErrorURL = regexp.MustCompile(`(?i)https?://[^[:space:]]+`)

func vkErrorMessageForDiagnosis(message string) string {
	return strings.ToLower(vkErrorURL.ReplaceAllString(message, " "))
}

// wallPostAPIError extracts diagnostics without logging arbitrary server text.
// VK can echo request values, including captions, access keys and signed URLs.
func wallPostAPIError(err *api.Error) error {
	message := vkErrorMessageForDiagnosis(err.Message)
	var details []string
	for _, phrase := range []string{
		"one of the parameters specified was missing or invalid",
		"wall post content is invalid", "invalid attachments", "attachments is invalid",
		"invalid attachment type", "attachment not found", "document not found", "invalid document",
		"access denied", "permission denied", "access key is required", "invalid access key", "invalid access_key", "access_key is required", "missing access_key",
		"message is empty", "message is required", "missing message", "text is required",
		"gif attachments are not supported", "gif is not supported", "unsupported gif",
		"invalid gif", "cannot publish a gif", "wrong_gif_file", "internal server error",
	} {
		if strings.Contains(message, phrase) {
			details = append(details, phrase)
		}
	}
	var fields []string
	for _, field := range []string{"owner_id", "from_group", "attachments", "message", "guid", "access_key", "primary_attachments_mode"} {
		if strings.Contains(message, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) > 0 {
		details = append(details, "parameters mentioned: "+strings.Join(fields, ", "))
	}
	if len(details) == 0 {
		details = append(details, "no recognized safe detail in error_msg")
	}
	if err.Subcode != 0 {
		details = append(details, fmt.Sprintf("subcode %d", err.Subcode))
	}
	return fmt.Errorf("VK wall.post API error %d (%s): %w", err.Code, strings.Join(details, "; "), err.Code)
}
