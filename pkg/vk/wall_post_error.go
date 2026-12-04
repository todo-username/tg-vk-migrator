package vk

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

var vkErrorURL = regexp.MustCompile(`(?i)https?://[^[:space:]]+`)

func vkErrorMessageForDiagnosis(message string) string {
	return strings.ToLower(vkErrorURL.ReplaceAllString(message, " "))
}

type wallPostError struct {
	code                api.ErrorType
	detail              string
	attachmentParameter bool
}

func (e *wallPostError) Error() string {
	return fmt.Sprintf("VK wall.post API error %d (%s): %s", e.code, e.detail, e.code.Error())
}

func (e *wallPostError) Unwrap() error { return e.code }

// WallPostAttachmentRejected recognizes a parameter rejection for attachments.
// The service still needs to confirm the type and identity of the attachment.
func WallPostAttachmentRejected(err error) bool {
	var response *wallPostError
	return errors.As(err, &response) && response.code == api.ErrParam && response.attachmentParameter
}

// VK's request_params is an echo of the request, not a list of invalid
// parameters. Extract known identifiers from the original error_msg instead.
var wallPostParameter = regexp.MustCompile(`\b(owner_id|from_group|attachments|message|guid|access_key|primary_attachments_mode|signed|publish_date|post_id|friends_only|copyright|close_comments|lat|long|place_id|services|topic_id)\b`)

func wallPostAccessFailure(message string) bool {
	for _, term := range []string{"access", "permission", "forbidden", "private", "authoriz", "доступ", "разрешен"} {
		if strings.Contains(message, term) {
			return true
		}
	}
	return false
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
	for _, field := range wallPostParameter.FindAllString(message, -1) {
		if !slices.Contains(fields, field) {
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
	return &wallPostError{
		code: err.Code, detail: strings.Join(details, "; "),
		attachmentParameter: len(fields) == 1 && fields[0] == "attachments" && !wallPostAccessFailure(message),
	}
}
