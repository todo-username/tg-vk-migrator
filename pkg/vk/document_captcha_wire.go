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

type captchaWire struct {
	remixID, contentType                     string
	hasChallenge, hasURL, hasTrace, required bool
}

func captchaRequest(req *http.Request) *captchaWire {
	if req.Method != http.MethodPost || req.URL.Path != "/method/docs.save" {
		return wallEditWire(req)
	}

	document, _ := req.Context().Value(documentRequestKey{}).(*documentRequest)

	if document == nil {
		return nil
	}

	return &document.captchaWire
}

// SDK не декодирует remixstlid. Читаем это поле только в JSON-ответе защищённой операции
// и возвращаем исходный ответ штатному декодеру SDK.
func readCaptchaResponse(req *http.Request, resp *http.Response) error {
	wire := captchaRequest(req)
	if wire == nil {
		return nil
	}

	// Для исторической правки сохраняем только признаки заголовков, без адреса и идентификатора запроса.
	if req.URL.Path != "/method/docs.save" {
		*wire = captchaWire{
			hasChallenge: resp.Header.Get("X-Challenge") != "",
			hasURL:       resp.Header.Get("X-Challenge-Url") != "",
			hasTrace:     resp.Header.Get("X-Trace-Id") != "",
			required:     resp.Header.Get("X-Challenge") == "required",
		}
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return nil
	}

	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body.Close()
	if err != nil || len(body) > limit {
		return errors.New("could not read VK CAPTCHA response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	var reader io.Reader = bytes.NewReader(body)
	switch resp.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		decoded, err := gzip.NewReader(reader)
		if err != nil {
			return errors.New("invalid VK CAPTCHA response encoding")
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
		wire.remixID = decodeCaptchaRemixID(envelope.Error.RemixID)
		wire.contentType = mediaType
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
