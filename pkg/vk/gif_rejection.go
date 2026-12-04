package vk

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

// GIFRejection describes an explicit format refusal. It carries only a stage,
// an optional document ID, and the sanitized API code.
type GIFRejection struct {
	Stage      string
	Attachment string
	Code       api.ErrorType
	detail     error
}

func (e *GIFRejection) Error() string {
	if e.detail != nil {
		return e.detail.Error()
	}
	if e.Code != 0 {
		return fmt.Sprintf("VK rejected GIF at %s (API code %d)", e.Stage, e.Code)
	}
	return "VK rejected GIF at " + e.Stage
}

func (e *GIFRejection) Unwrap() error {
	if e.Code != 0 {
		return e.Code
	}
	return nil
}

var rejectedGIFDocument = regexp.MustCompile(`\b(doc-?[0-9]+_[0-9]+)(?:_[a-z0-9_-]+)?\b`)

func gifAPIRejection(method string, response *api.Error, params []api.Params) *GIFRejection {
	switch method {
	case "wall.post":
		if response.Code != api.ErrParam && response.Code != api.ErrWallAddPost {
			return nil
		}
	case "docs.save":
		if response.Code != api.ErrParam && response.Code != api.ErrSaveFile {
			return nil
		}
		gif := false
		for _, param := range params {
			if title, _ := param["title"].(string); strings.HasSuffix(strings.ToLower(title), ".gif") {
				gif = true
				break
			}
		}
		if !gif {
			return nil
		}
	default:
		return nil
	}

	message := vkErrorMessageForDiagnosis(response.Message)
	if method == "wall.post" && (strings.Contains(message, "access_key") &&
		(strings.Contains(message, "missing access_key") || strings.Contains(message, "invalid access_key") ||
			strings.Contains(message, "access_key is required")) ||
		strings.Contains(message, "access key is required") || strings.Contains(message, "invalid access key")) {
		return nil
	}
	if !strings.Contains(message, "wrong_gif_file") &&
		!strings.Contains(message, "invalid gif") &&
		!strings.Contains(message, "unsupported gif") &&
		!strings.Contains(message, "gif is not supported") &&
		!strings.Contains(message, "gif attachments are not supported") &&
		!strings.Contains(message, "cannot publish a gif") {
		return nil
	}
	rejection := &GIFRejection{Stage: method, Code: response.Code}
	if method == "wall.post" {
		matches := rejectedGIFDocument.FindAllStringSubmatch(message, -1)
		if len(matches) == 1 {
			rejection.Attachment = matches[0][1]
		} else if len(matches) > 1 {
			// A list of IDs does not identify a specific rejected document.
			return nil
		}
	}
	return rejection
}
