package vk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"time"
)

// AudioProbe использует авторизацию, версию API и ограничитель мигратора.
// На каждый этап приходится одна HTTP-попытка, включая операции с неопределённым исходом.
type AudioProbe struct {
	Client *Client
	Report func(AudioProbeEvent)
}

type AudioProbeEvent struct {
	Method      string `json:"method"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	HTTPStatus  int    `json:"http_status"`
	VKCode      int    `json:"vk_code"`
	Result      string `json:"result"`
	Description string `json:"description,omitempty"`
}

type AudioProbeObject struct {
	Type      string `json:"type"`
	OwnerID   int64  `json:"owner_id"`
	ID        int64  `json:"id"`
	AccessKey string `json:"access_key,omitempty"`
}

func (o AudioProbeObject) Valid() bool {
	return (o.Type == "doc" || o.Type == "audio_message") && o.OwnerID != 0 && o.ID > 0 &&
		(o.AccessKey == "" || documentAccessKey.MatchString(o.AccessKey))
}

func (o AudioProbeObject) reference() string {
	return fmt.Sprintf("%d_%d", o.OwnerID, o.ID)
}

func (p AudioProbe) CheckUploadServer(ctx context.Context, groupID, peerID int64, mode string) error {
	_, err := p.findUploadServer(ctx, groupID, peerID, mode)

	return err
}

func (p AudioProbe) findUploadServer(ctx context.Context, groupID, peerID int64, mode string) (string, error) {
	method := "docs.getWallUploadServer"
	form := url.Values{"group_id": {decimal(groupID)}}
	switch mode {
	case "voice":
		method = "docs.getMessagesUploadServer"
		form = url.Values{"type": {"audio_message"}, "peer_id": {decimal(peerID)}}
	case "audio":
		method = "audio.getUploadServer"
		form = nil
	}

	var server struct {
		URL string `json:"upload_url"`
	}

	err := p.apiCall(ctx, method, form, false, &server, func() bool {
		u, err := url.Parse(server.URL)

		return err == nil && u.Hostname() != "" && u.User == nil && u.Scheme == "https"
	})

	return server.URL, err
}

func (p AudioProbe) Upload(ctx context.Context, groupID, peerID int64, mode, filename, mimeType string, file []byte) (AudioProbeObject, error) {
	var object AudioProbeObject
	if mode != "doc" && mode != "voice" {
		return object, fmt.Errorf("invalid upload mode")
	}

	server, err := p.findUploadServer(ctx, groupID, peerID, mode)
	if err != nil {
		return object, err
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", filename))
	header.Set("Content-Type", mimeType)

	part, err := writer.CreatePart(header)
	if err != nil {
		return object, fmt.Errorf("could not prepare multipart body")
	}

	if _, err := part.Write(file); err != nil {
		return object, fmt.Errorf("could not write multipart body")
	}

	if err := writer.Close(); err != nil {
		return object, fmt.Errorf("could not close multipart body")
	}

	var receipt struct {
		File  string `json:"file"`
		Error string `json:"error"`
		Code  int    `json:"error_code"`
	}
	err = p.exchange(ctx, time.Now(), "multipart", server, writer.FormDataContentType(), &body, 3*time.Minute, false, func(data []byte, event *AudioProbeEvent) bool {
		if json.Unmarshal(data, &receipt) != nil {
			return false
		}

		switch receipt.Error {
		case "wrong_mp3_file", "wrong_m4a_file", "wrong_ogg_file", "wrong_wav_file", "wrong_flac_file":
			event.Result, event.Description = "format_rejected", receipt.Error
		default:
			if receipt.Error != "" || receipt.Code != 0 {
				event.Result, event.Description = "transfer_rejected", "upload server rejected the file"
			}
		}

		event.VKCode = receipt.Code

		return receipt.File != ""
	})
	if err != nil {
		return object, err
	}

	var save map[string]json.RawMessage
	err = p.apiCall(ctx, "docs.save", url.Values{"file": {receipt.File}, "title": {filename}}, true, &save, func() bool {
		var kind string
		if json.Unmarshal(save["type"], &kind) != nil {
			return false
		}

		switch kind {
		case "doc", "audio_message", "graffiti":
		default:
			return false
		}

		if json.Unmarshal(save[kind], &object) != nil {
			return false
		}

		object.Type = kind

		// Сохраняем ID, даже если полученный тип или ключ не подходит для публикации.
		return object.OwnerID != 0 && object.ID > 0
	})

	return object, err
}

func (p AudioProbe) LookupDocument(ctx context.Context, object AudioProbeObject) (bool, error) {
	var list []AudioProbeObject
	found, hasKey := false, false

	err := p.apiCall(ctx, "docs.getById", url.Values{"docs": {object.reference()}}, false, &list, func() bool {
		for _, item := range list {
			if item.OwnerID == object.OwnerID && item.ID == object.ID {
				found, hasKey = true, item.AccessKey != ""
			}
		}

		return found
	})

	return hasKey, err
}

// Publish пробует передать тип вложения из ответа VK в ссылке для стены.
// Синтаксис audio_message для этих методов экспериментальный.
func (p AudioProbe) Publish(ctx context.Context, groupID, postID int64, target, label string, object AudioProbeObject) (int64, error) {
	if !object.Valid() || groupID <= 0 {
		return 0, fmt.Errorf("invalid attachment or wall")
	}

	attachment := object.Type + object.reference()
	if object.AccessKey != "" {
		attachment += "_" + object.AccessKey
	}

	form := url.Values{"owner_id": {decimal(-groupID)}, "attachments": {attachment}, "message": {"VK audio probe " + label}}
	method := "wall.post"
	switch {
	case target == "post":
		form.Set("from_group", "1")
	case target == "comment" && postID > 0:
		method = "wall.createComment"
		form.Set("post_id", decimal(postID))
		form.Set("from_group", decimal(groupID))
	default:
		return 0, fmt.Errorf("invalid publication target")
	}

	var result struct {
		PostID    int64 `json:"post_id"`
		CommentID int64 `json:"comment_id"`
	}
	var id int64

	err := p.apiCall(ctx, method, form, true, &result, func() bool {
		id = result.PostID

		if target == "comment" {
			id = result.CommentID
		}

		return id > 0
	})

	return id, err
}

type AudioProbeAttachment struct {
	Type         string `json:"type"`
	OwnerID      int64  `json:"owner_id,omitempty"`
	ID           int64  `json:"id,omitempty"`
	HasAccessKey bool   `json:"has_access_key"`
}

type audioProbeWallItem struct {
	ID          int64                        `json:"id"`
	OwnerID     int64                        `json:"owner_id"`
	PostID      int64                        `json:"post_id"`
	Attachments []map[string]json.RawMessage `json:"attachments"`
}

func (p AudioProbe) ReadPublication(ctx context.Context, groupID, postID, id int64, target string) ([]AudioProbeAttachment, error) {
	method := "wall.getById"
	form := url.Values{"posts": {fmt.Sprintf("%d_%d", -groupID, id)}}
	if target == "comment" {
		method = "wall.getComment"
		form = url.Values{"owner_id": {decimal(-groupID)}, "comment_id": {decimal(id)}}
	}

	var raw json.RawMessage
	var found []AudioProbeAttachment

	err := p.apiCall(ctx, method, form, false, &raw, func() bool {
		var wrapped struct {
			Items []audioProbeWallItem `json:"items"`
		}
		if json.Unmarshal(raw, &wrapped) != nil && json.Unmarshal(raw, &wrapped.Items) != nil {
			return false
		}

		for _, item := range wrapped.Items {
			if item.ID != id || (target == "post" && item.OwnerID != -groupID) ||
				(target == "comment" && item.PostID != 0 && item.PostID != postID) {
				continue
			}

			found = make([]AudioProbeAttachment, 0, len(item.Attachments))

			for _, attachment := range item.Attachments {
				var kind string
				_ = json.Unmarshal(attachment["type"], &kind)

				var object AudioProbeObject
				_ = json.Unmarshal(attachment[kind], &object)

				switch kind {
				case "doc", "audio_message", "audio", "video", "photo", "graffiti", "link", "podcast", "poll":
				default:
					kind = "unknown"
				}

				found = append(found, AudioProbeAttachment{kind, object.OwnerID, object.ID, object.AccessKey != ""})
			}

			return true
		}

		return false
	})

	return found, err
}

func decimal(id int64) string { return strconv.FormatInt(id, 10) }

func (p AudioProbe) apiCall(ctx context.Context, method string, form url.Values, mutation bool, dest any, validate func() bool) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	start := time.Now()
	event := AudioProbeEvent{Method: method}

	token, err := p.Client.tokens.AccessToken(ctx)
	if err != nil || token == "" {
		event.Result, event.Description = "authorization_failed", "VK credentials unavailable"

		return p.finish(start, event)
	}

	if err := p.Client.rateLimiter.Wait(ctx); err != nil {
		event.Result, event.Description = "not_sent", "rate limiter wait interrupted"

		return p.finish(start, event)
	}

	if form == nil {
		form = make(url.Values)
	}

	form.Set("access_token", token)
	form.Set("v", p.Client.api.Version)

	return p.exchange(ctx, start, method, p.Client.api.MethodURL+method, "application/x-www-form-urlencoded",
		bytes.NewBufferString(form.Encode()), time.Minute, mutation, func(data []byte, event *AudioProbeEvent) bool {
			var reply struct {
				Response json.RawMessage `json:"response"`
				Error    *struct {
					Code int `json:"error_code"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &reply) != nil {
				return false
			}

			if reply.Error != nil && reply.Error.Code != 0 {
				event.VKCode = reply.Error.Code
				event.Result, event.Description = probeVKError(method, event.VKCode)

				return false
			}

			return len(reply.Response) != 0 && json.Unmarshal(reply.Response, dest) == nil && validate()
		})
}

func probeVKError(method string, code int) (string, string) {
	switch code {
	case 3, 23:
		return "method_unavailable", "VK method is unknown or disabled"
	case 5, 7, 15, 20, 27, 28, 200, 201, 203, 210, 211, 212, 213, 901, 917:
		return "access_denied", "VK denied access or authorization"
	case 6, 9, 29:
		return "rate_limited", "VK request limit reached"
	case 1, 10:
		if method == "docs.save" || method == "wall.post" || method == "wall.createComment" {
			return "unknown_outcome", "VK internal error during object creation"
		}

		return "temporary_failure", "VK internal error"
	}

	if method == "wall.post" || method == "wall.createComment" {
		return "publication_rejected", "VK rejected publication"
	}

	return "vk_rejected", "VK returned an API error"
}

func (p AudioProbe) exchange(ctx context.Context, start time.Time, method, endpoint, contentType string, body io.Reader, timeout time.Duration,
	mutation bool, decode func([]byte, *AudioProbeEvent) bool,
) error {
	event := AudioProbeEvent{Method: method}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		event.Result, event.Description = "not_sent", "invalid request"

		return p.finish(start, event)
	}

	req.Header.Set("Content-Type", contentType)
	client := *p.Client.httpClient
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	event.Result = "temporary_failure"

	if mutation {
		event.Result = "unknown_outcome"
	}

	if err != nil {
		event.Description = "HTTP request failed"

		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			event.Description = "HTTP request timed out"
		}

		return p.finish(start, event)
	}

	defer resp.Body.Close()

	event.HTTPStatus = resp.StatusCode
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		event.Result, event.Description = "access_denied", "HTTP access denied"
	case resp.StatusCode == http.StatusTooManyRequests:
		event.Result, event.Description = "rate_limited", "HTTP request limit reached"
	case method == "multipart" && resp.StatusCode == http.StatusUnsupportedMediaType:
		event.Result, event.Description = "format_rejected", "server rejected multipart media type"
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
		event.Description = "HTTP server failure"
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		event.Result, event.Description = "http_rejected", "unexpected HTTP status"
	default:
		const maxResponse = 2 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if err != nil || len(data) > maxResponse {
			event.Description = "response could not be read"
			break
		}

		event.Result, event.Description = "", ""
		valid := decode(data, &event)

		if event.Result == "" {
			switch {
			case valid:
				event.Result = "ok"
			case mutation:
				event.Result, event.Description = "unknown_outcome", "response has no usable object identity"
			default:
				event.Result, event.Description = "unverified", "response has no matching object or usable data"
			}
		}
	}

	return p.finish(start, event)
}

func (p AudioProbe) finish(start time.Time, event AudioProbeEvent) error {
	event.ElapsedMS = time.Since(start).Milliseconds()

	if p.Report != nil {
		p.Report(event)
	}

	if event.Result != "ok" {
		return fmt.Errorf("%s: %s", event.Method, event.Result)
	}

	return nil
}
