package vk

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

func documentSaveRequest(req *http.Request) *documentRequest {
	if req.Method != http.MethodPost || req.URL.Path != "/method/docs.save" {
		return nil
	}

	document, _ := req.Context().Value(documentRequestKey{}).(*documentRequest)

	return document
}

// SDK не декодирует remixstlid. Читаем это поле только в JSON-ответе docs.save
// с защищённой резервацией и возвращаем исходный ответ штатному декодеру SDK.
func readDocumentCaptchaResponse(req *http.Request, resp *http.Response) error {
	document := documentSaveRequest(req)
	if document == nil {
		return nil
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return nil
	}

	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body.Close()
	if err != nil || len(body) > limit {
		return errors.New("could not read VK document response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	var reader io.Reader = bytes.NewReader(body)
	switch resp.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		decoded, err := gzip.NewReader(reader)
		if err != nil {
			return errors.New("invalid VK document response encoding")
		}
		defer decoded.Close()
		reader = decoded
	default:
		return nil
	}

	var envelope struct {
		Error struct {
			Code    api.ErrorType   `json:"error_code"`
			RemixID json.RawMessage `json:"remixstlid"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(reader, limit)).Decode(&envelope); err == nil && envelope.Error.Code == api.ErrCaptcha {
		document.remixID = decodeCaptchaRemixID(envelope.Error.RemixID)
		document.contentType = mediaType
	}

	return nil
}

func decodeCaptchaRemixID(raw json.RawMessage) string {
	value := string(raw)
	if strings.HasPrefix(value, `"`) && json.Unmarshal(raw, &value) != nil {
		return ""
	}
	if !validCaptchaRemixID(value) {
		return ""
	}

	return value
}

func validCaptchaRemixID(value string) bool {
	return value != "" && len(value) <= 64 && strings.Trim(value, "0123456789") == ""
}
