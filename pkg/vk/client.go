package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/api/params"
	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

type Client struct {
	pollProbe   bool
	api         *api.VK
	tokens      TokenProvider
	rateLimiter *ratelimiter.RateLimiter
	log         logger.Logger
	httpClient  *http.Client
}

var ErrDocumentUploadDenied = errors.New("VK denied access to the document upload server")

func IsDocumentFormatRejected(err error) bool {
	var uploadErr *api.UploadError

	return errors.As(err, &uploadErr) && (uploadErr.Err == "wrong_mp3_file" || uploadErr.Err == "wrong_m4a_file")
}

type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
	// ForceRefresh обновляет токен, отвергнутый VK. Для статического токена возвращает ошибку.
	ForceRefresh(ctx context.Context, failedToken string) (string, error)
}

type StaticToken string

func (t StaticToken) AccessToken(context.Context) (string, error) { return string(t), nil }

func (t StaticToken) ForceRefresh(context.Context, string) (string, error) {
	return "", errors.New("VK_ACCESS_TOKEN is invalid or expired")
}

func NewClient(tokens TokenProvider, rateLimiter *ratelimiter.RateLimiter, log logger.Logger) *Client {
	vkAPI := api.NewVK("")
	vkAPI.Limit = 0 // Один общий лимитер для вызовов и повторов.
	vkAPI.Client = &http.Client{Transport: rateLimitTransport{http.DefaultTransport}, Timeout: time.Minute}
	client := &Client{
		api:         vkAPI,
		tokens:      tokens,
		rateLimiter: rateLimiter,
		log:         log,
		// Загрузка больших видео/документов может занимать минуты.
		httpClient: &http.Client{Timeout: 30 * time.Minute},
	}
	vkAPI.Handler = client.request

	return client
}

var errPublicationNotSent = errors.New("VK publication request was not sent")

func publicationPreflightError(method string, err error) error {
	switch method {
	case "wall.post", "wall.createComment", "stories.save", "polls.create",
		"video.save", "photos.getWallUploadServer", "docs.getWallUploadServer", "photos.saveWallPhoto", "docs.save",
		"stories.getPhotoUploadServer", "stories.getVideoUploadServer",
		"photos.getOwnerPhotoUploadServer", "photos.getChatUploadServer":
		return fmt.Errorf("%w: %w", errPublicationNotSent, err)
	default:
		return err
	}
}

type singleCommentPublicationKey struct{}

// WithSingleCommentPublicationAttempt отключает внутренние повторы пробной публикации.
func WithSingleCommentPublicationAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleCommentPublicationKey{}, true)
}

type historicalEditPacingKey struct{}

type historicalEditPacing struct {
	wait   func(context.Context) error
	finish func()
}

// WithHistoricalEditPacing задаёт интервал между запросами редактирования фонового исторического прохода.
func WithHistoricalEditPacing(ctx context.Context, wait func(context.Context) error, finish func()) context.Context {
	return context.WithValue(ctx, historicalEditPacingKey{}, historicalEditPacing{wait: wait, finish: finish})
}

func (c *Client) request(method string, params ...api.Params) (api.Response, error) {
	const maxRateLimitRetries = 4
	ctx := context.Background()
	for _, param := range params {
		if requestCtx, ok := param[":context"].(context.Context); ok {
			ctx = requestCtx
		}
	}

	token, err := c.tokens.AccessToken(ctx)
	if err != nil {
		return api.Response{}, publicationPreflightError(method, fmt.Errorf("get VK token: %w", uploadTransportError(err)))
	}

	if req, _ := ctx.Value(documentRequestKey{}).(*documentRequest); req != nil && req.state.TokenHash != "" &&
		fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != req.state.TokenHash {
		return api.Response{}, errors.New("VK credential changed since document upload")
	}

	edit, _ := ctx.Value(wallEditKey{}).(*wallEditRequest)
	if method != "wall.edit" && method != "wall.editComment" {
		edit = nil
	}
	restoreEdit := method == "wall.editComment" && ctx.Value(commentRestoreEditKey{}) != nil
	pacing, paced := ctx.Value(historicalEditPacingKey{}).(historicalEditPacing)
	paced = paced && edit != nil

	last := params[len(params)-1]
	var resp api.Response
	refreshed := false
	parent, _ := ctx.Value(verifiedReplyParentKey{}).(verifiedReplyParent)
	replyID, _ := params[0]["reply_to_comment"].(int)
	guid, _ := params[0]["guid"].(string)
	canRetryReply := method == "wall.createComment" && guid != "" && replyID > 0 && int64(replyID) == parent.id
	replyRetries := 0
	retryingReply := false
	for attempt := 0; ; attempt++ {
		if paced {
			if waitErr := pacing.wait(ctx); waitErr != nil {
				// Если повтор не помещается в срок прохода, сохраняем отказ уже отправленного запроса.
				if attempt > 0 {
					return resp, err
				}

				return resp, waitErr
			}
		}

		if err := c.rateLimiter.Wait(ctx); err != nil {
			if attempt == 0 || retryingReply {
				err = publicationPreflightError(method, err)
			}

			return resp, err
		}

		if retryingReply && !parent.recent() {
			return resp, err
		}

		retryingReply = false
		last["access_token"] = token

		if method == "docs.save" {
			if err := c.checkpointDocumentRequest(ctx, token); err != nil {
				return resp, err
			}
		}

		if edit != nil {
			if err := edit.prepare(method, token, last, c.tokens); err != nil {
				return resp, err
			}
		}

		resp, err = c.api.DefaultHandler(method, params...)
		if paced {
			pacing.finish()
		}

		var httpLimit *httpRateLimitError
		isHTTPRateLimit := errors.As(err, &httpLimit)

		var requestErr *url.Error
		var responseErr *api.Error
		switch {
		case isHTTPRateLimit:
			err = httpLimit
		case errors.As(err, &requestErr):
			err = uploadTransportError(requestErr)
		case errors.As(err, &responseErr) && responseErr.Code == api.ErrCaptcha:
			challenge := &CaptchaError{Method: method, SID: responseErr.CaptchaSID, Image: responseErr.CaptchaImg,
				RedirectURI: responseErr.RedirectURI, Subcode: responseErr.Subcode}
			if edit != nil {
				return api.Response{}, c.captureWallCaptcha(edit, challenge)
			}

			return api.Response{}, captureDocumentCaptcha(ctx, challenge)
		case errors.As(err, &responseErr):
			// Текст ошибки и параметры запроса могут содержать данные доступа к загрузке.
			if rejected := gifAPIRejection(method, responseErr, params); rejected != nil {
				if method == "wall.post" {
					rejected.detail = wallPostAPIError(responseErr)
				}

				err = rejected
			} else if method == "wall.post" {
				err = wallPostAPIError(responseErr)
				if hasPollAttachment(params) {
					err = pollAPIError(method, responseErr, err, token)
				}
			} else if c.pollProbe {
				err = pollAPIError(method, responseErr, responseErr.Code, token)
			} else if method == "wall.createComment" {
				err = commentAPIError(responseErr)
			} else {
				err = fmt.Errorf("VK API error %d: %w", responseErr.Code, responseErr.Code)
			}
		}

		if method == "wall.delete" {
			return resp, err
		}

		if once, _ := ctx.Value(singleCommentPublicationKey{}).(bool); method == "wall.createComment" && once {
			return resp, err
		}

		if errors.Is(err, api.ErrAuth) && !refreshed && ctx.Value(documentRequestKey{}) == nil && (edit == nil || edit.state.TokenHash == "") {
			updated, refreshErr := c.tokens.ForceRefresh(ctx, token)
			if refreshErr != nil {
				return resp, fmt.Errorf("%w (VK token refresh failed)", err)
			}
			if restoreEdit {
				return resp, err
			}

			token, refreshed = updated, true
			c.log.Info("VK token refreshed after authorization error")
			continue
		}

		if c.pollProbe {
			return resp, err
		}

		// Используем общий лимит попыток с повторами при ограничении частоты.
		// Запрос с неизвестным результатом больше не повторяется.
		retryingReply = canRetryReply && replyRetries < 3 && attempt < maxRateLimitRetries &&
			parent.recent() && responseErr != nil && replyParentParameterError(responseErr)
		if retryingReply {
			delay := time.Second << replyRetries
			replyRetries++
			timer := time.NewTimer(delay)

			select {
			case <-ctx.Done():
				timer.Stop()

				return resp, publicationPreflightError(method, ctx.Err())
			case <-timer.C:
				continue
			}
		}

		if !isHTTPRateLimit && !errors.Is(err, api.ErrTooMany) && !errors.Is(err, api.ErrFlood) {
			return resp, err
		}

		delay := time.Second << min(attempt, maxRateLimitRetries)
		if isHTTPRateLimit {
			delay = max(delay, httpLimit.retryAfter)
		}

		c.rateLimiter.Pause(delay)
		c.log.Warn("VK rate limit reached", "method", method, "delay", delay)

		if attempt >= maxRateLimitRetries || restoreEdit || ctx.Value(documentRequestKey{}) != nil || (edit != nil && edit.proof != "") {
			return resp, err
		}
	}
}

// PublicationRejected сообщает, что VK отклонил операцию или запрос не был отправлен.
func PublicationRejected(err error) bool {
	return errors.Is(err, errPublicationNotSent) || errors.Is(err, api.ErrAuth) || errors.Is(err, api.ErrPermission) ||
		errors.Is(err, api.ErrAccess) || errors.Is(err, api.ErrParam) ||
		errors.Is(err, api.ErrTooMany) || errors.Is(err, api.ErrFlood) ||
		errors.Is(err, api.ErrWallAccessAddReply) || errors.Is(err, api.ErrWallAccessReplies) ||
		errors.Is(err, api.ErrWallLinksForbidden) || errors.Is(err, api.ErrWallReplyOwnerFlood) ||
		errors.Is(err, api.ErrWallAddPost) || errors.Is(err, api.ErrPollsAccess)
}

// CreatePost публикует пост на стене сообщества. guid защищает от повторной публикации одной и той же записи (VK хранит его около часа).
func (c *Client) CreatePost(ctx context.Context, groupID int64, text string, attachments []string, guid string, carousel bool) (int64, error) {
	builder := params.NewWallPostBuilder()
	builder.OwnerID(int(-groupID)) // Отрицательный ID для групп
	builder.Message(text)
	builder.FromGroup(true)

	if guid != "" {
		builder.GUID(guid)
	}

	if len(attachments) > 0 {
		builder.Attachments(attachments)
	}

	if mode := postAttachmentMode(attachments, carousel); mode != "" {
		builder.Params["primary_attachments_mode"] = mode
	}

	for _, attachment := range attachments {
		if strings.HasPrefix(attachment, "poll") {
			c.log.Info("Submitting VK wall post with poll", "owner_id", -groupID,
				"from_group", true, "v", c.api.Version, "poll_attachment", attachment,
				"attachment_count", len(attachments), "has_message", text != "", "has_guid", guid != "")
			break
		}
	}

	response, err := c.api.WallPost(builder.Params.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("failed to create post: %w", err)
	}

	if response.PostID <= 0 {
		return 0, errors.New("VK returned no published post ID")
	}

	c.log.Info("VK post created",
		"group_id", groupID,
		"post_id", response.PostID)

	return int64(response.PostID), nil
}

func postAttachmentMode(attachments []string, carousel bool) string {
	visual := 0
	for _, attachment := range attachments {
		if strings.HasPrefix(attachment, "photo") || strings.HasPrefix(attachment, "video") {
			visual++
		}
	}

	if visual < 2 {
		return ""
	}

	if carousel {
		return "carousel"
	}

	return "grid"
}

func (c *Client) EditPostText(ctx context.Context, groupID, postID int64, text string, attachments []string, carousel bool) error {
	request := api.Params{"owner_id": -groupID, "post_id": postID, "message": text}
	if len(attachments) > 0 {
		request["attachments"] = strings.Join(attachments, ",")
	}

	if mode := postAttachmentMode(attachments, carousel); mode != "" {
		request["primary_attachments_mode"] = mode
	}

	result, err := c.api.WallEdit(request.WithContext(ctx))
	if err != nil {
		return err
	}

	if int64(result.PostID) != postID {
		return fmt.Errorf("VK did not confirm editing post %d", postID)
	}

	return nil
}

func (c *Client) EditComment(ctx context.Context, groupID, commentID int64, text string, attachments ...string) error {
	request := api.Params{"owner_id": -groupID, "comment_id": commentID, "message": text}
	if len(attachments) > 0 {
		request["attachments"] = strings.Join(keyedCommentPhotos(ctx, attachments), ",")
	}

	result, err := c.api.WallEditComment(request.WithContext(ctx))
	if err != nil {
		return err
	}

	if result != 1 {
		return fmt.Errorf("VK did not confirm editing comment %d", commentID)
	}

	return nil
}

func (c *Client) UploadPhoto(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	photo, err := c.savePhoto(ctx, groupID, fileBytes, fileName)
	if err != nil {
		return "", "", err
	}

	id := fmt.Sprintf("%d_%d", photo.OwnerID, photo.ID)
	c.log.Info("Photo uploaded to VK", "attachment", id)

	return "photo", id, nil
}

func (c *Client) savePhoto(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (object.PhotosPhoto, error) {
	builder := params.NewPhotosGetWallUploadServerBuilder()
	builder.GroupID(int(groupID))

	uploadServer, err := c.api.PhotosGetWallUploadServer(builder.Params.WithContext(ctx))
	if err != nil {
		return object.PhotosPhoto{}, beforeMediaSave(fmt.Errorf("get VK photo upload server: %w", err))
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("photo", fileName)
	if err != nil {
		return object.PhotosPhoto{}, fmt.Errorf("failed to create form file: %w", err)
	}

	if _, err := part.Write(fileBytes); err != nil {
		return object.PhotosPhoto{}, fmt.Errorf("failed to copy file: %w", err)
	}

	if err := writer.Close(); err != nil {
		return object.PhotosPhoto{}, fmt.Errorf("finish multipart upload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadServer.UploadURL, body)
	if err != nil {
		return object.PhotosPhoto{}, beforeMediaSave(uploadTransportError(err))
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return object.PhotosPhoto{}, beforeMediaSave(uploadTransportError(err))
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return object.PhotosPhoto{}, beforeMediaSave(fmt.Errorf("VK photo transfer returned HTTP %d", resp.StatusCode))
	}

	uploadResp := struct {
		Server int    `json:"server"`
		Photo  string `json:"photo"`
		Hash   string `json:"hash"`
	}{}

	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return object.PhotosPhoto{}, beforeMediaSave(fmt.Errorf("decode VK photo transfer response: %w", uploadTransportError(err)))
	}

	if uploadResp.Photo == "" || uploadResp.Photo == "[]" {
		return object.PhotosPhoto{}, beforeMediaSave(errors.New("VK returned no preliminary photo receipt"))
	}

	saveBuilder := params.NewPhotosSaveWallPhotoBuilder()
	saveBuilder.GroupID(int(groupID))
	saveBuilder.Photo(uploadResp.Photo)
	saveBuilder.Server(uploadResp.Server)
	saveBuilder.Hash(uploadResp.Hash)

	photos, err := c.api.PhotosSaveWallPhoto(saveBuilder.Params.WithContext(ctx))
	if err != nil {
		return object.PhotosPhoto{}, fmt.Errorf("failed to save photo: %w", err)
	}

	if len(photos) == 0 {
		return object.PhotosPhoto{}, errors.New("no photo saved")
	}

	return photos[0], nil
}

type videoUploadReservationKey struct{}

// WithVideoUploadReservation сохраняет идентификатор VK перед передачей файла.
func WithVideoUploadReservation(ctx context.Context, save func(string) error) context.Context {
	return context.WithValue(ctx, videoUploadReservationKey{}, save)
}

type videoUploadReceipt struct {
	api.UploadError
	VideoID *int  `json:"video_id"`
	Size    int64 `json:"size"`
}

func (c *Client) UploadVideo(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	builder := params.NewVideoSaveBuilder()
	builder.GroupID(int(groupID))
	builder.Name(fileName)
	builder.Wallpost(false)

	videoSave, err := c.api.VideoSave(builder.Params.WithContext(ctx))
	if err != nil {
		return "", "", fmt.Errorf("failed to save video: %w", err)
	}

	if videoSave.OwnerID == 0 || videoSave.VideoID <= 0 {
		return "", "", errors.New("VK did not return a valid video identity")
	}

	attachmentID := fmt.Sprintf("%d_%d", videoSave.OwnerID, videoSave.VideoID)
	reservation := attachmentID
	if videoSave.AccessKey != "" {
		reservation += "_" + videoSave.AccessKey
	}

	if save, ok := ctx.Value(videoUploadReservationKey{}).(func(string) error); ok {
		if err := save(reservation); err != nil {
			return "", "", fmt.Errorf("save VK video reservation: %w", err)
		}
	}

	req, err := newMediaUploadRequest(ctx, videoSave.UploadURL, "video_file", fileName, "application/octet-stream", fileBytes)
	if err != nil {
		return "", "", fmt.Errorf("create VK video transfer request: %w", uploadTransportError(err))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("transfer VK video: %w", uploadTransportError(err))
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("video upload failed with status: %d", resp.StatusCode)
	}

	var response struct {
		videoUploadReceipt
		Response *videoUploadReceipt `json:"response"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return "", "", fmt.Errorf("decode VK video upload response: %w", err)
	}

	receipt := response.videoUploadReceipt
	if receipt.Code != 0 || receipt.Err != "" {
		return "", "", fmt.Errorf("VK rejected video transfer (code %d)", receipt.Code)
	}

	if response.Response != nil {
		receipt = *response.Response
		if receipt.Code != 0 || receipt.Err != "" {
			return "", "", fmt.Errorf("VK rejected video transfer (code %d)", receipt.Code)
		}
	}

	// Сервер загрузки может подтвердить передачу размером или идентификатором видео.
	if receipt.VideoID != nil && *receipt.VideoID != videoSave.VideoID ||
		receipt.VideoID == nil && receipt.Size <= 0 {
		return "", "", errors.New("VK did not confirm the video transfer")
	}

	c.log.Info("Video uploaded to VK",
		"attachment", attachmentID, "has_access_key", videoSave.AccessKey != "")

	return "video", reservation, nil
}

// newMediaUploadRequest буферизует только служебные поля multipart и повторяет те же байты при редиректе с сохранением метода.
func newMediaUploadRequest(ctx context.Context, uploadURL, field, fileName, contentType string, data []byte) (*http.Request, error) {
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition(field, fileName))
	header.Set("Content-Type", contentType)

	if _, err := writer.CreatePart(header); err != nil {
		return nil, err
	}

	partOffset := envelope.Len()
	if err := writer.Close(); err != nil {
		return nil, err
	}

	frame := envelope.Bytes()
	body := func() io.Reader {
		return io.MultiReader(bytes.NewReader(frame[:partOffset]), bytes.NewReader(data), bytes.NewReader(frame[partOffset:]))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, body())
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.ContentLength = int64(len(frame)) + int64(len(data))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body()), nil }

	return req, nil
}

func (c *Client) UploadDocument(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	return c.uploadDocument(ctx, groupID, fileBytes, fileName, false)
}

// UploadWallGIF сохраняет ключ доступа к документу для вложения на стене.
func (c *Client) UploadWallGIF(ctx context.Context, groupID int64, fileBytes []byte, fileName string) (string, string, error) {
	return c.uploadDocument(ctx, groupID, fileBytes, fileName, true)
}

func (c *Client) uploadDocument(ctx context.Context, groupID int64, fileBytes []byte, fileName string, keepAccessKey bool) (string, string, error) {
	builder := params.NewDocsGetWallUploadServerBuilder()
	builder.GroupID(int(groupID))

	uploadServer, err := c.api.DocsGetWallUploadServer(builder.Params.WithContext(ctx))
	if err != nil {
		if errors.Is(err, api.ErrAccess) {
			return "", "", fmt.Errorf("%w: %w", ErrDocumentUploadDenied, err)
		}

		return "", "", beforeMediaSave(fmt.Errorf("get VK document upload server: %w", err))
	}

	isGIF := strings.HasSuffix(strings.ToLower(fileName), ".gif")
	contentType := "application/octet-stream"
	if strings.HasSuffix(strings.ToLower(fileName), ".mp3") {
		contentType = "audio/mpeg"
	} else if strings.HasSuffix(strings.ToLower(fileName), ".m4a") {
		contentType = "audio/mp4"
	} else if isGIF {
		contentType = "image/gif"
	}

	req, err := newMediaUploadRequest(ctx, uploadServer.UploadURL, "file", fileName, contentType, fileBytes)
	if err != nil || req.URL.Hostname() == "" || req.URL.User != nil ||
		(req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return "", "", beforeMediaSave(errors.New("VK returned an invalid document upload URL"))
	}

	// net/http меняет POST на GET при 301, 302 и 303.
	// Передача multipart допускает редирект с сохранением метода.
	// Другие редиректы считаются сбоями передачи.
	client := *c.httpClient
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.Method != http.MethodPost || len(via) >= 10 {
			return http.ErrUseLastResponse
		}

		if c.httpClient.CheckRedirect != nil {
			return c.httpClient.CheckRedirect(next, via)
		}

		return nil
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", "", documentTransferError(err)
	}

	defer resp.Body.Close()

	if isGIF && resp.StatusCode == http.StatusUnsupportedMediaType {
		return "", "", beforeMediaSave(&GIFRejection{Stage: "document transfer (HTTP 415)"})
	}

	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("VK document transfer returned HTTP %d", resp.StatusCode)
		switch resp.StatusCode {
		case http.StatusRequestEntityTooLarge:
			return "", "", documentTransferFailure(ErrDocumentTooLarge)
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusProxyAuthRequired:
			return "", "", beforeMediaSave(statusErr)
		default:
			return "", "", documentTransferFailure(statusErr)
		}
	}

	uploadResp := struct {
		File string `json:"file"`
		api.UploadError
	}{}

	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return "", "", fmt.Errorf("read VK document transfer response: %w", documentTransferError(err))
	}

	if uploadResp.Err != "" || uploadResp.Code != 0 {
		if isGIF && uploadResp.Err == "wrong_gif_file" {
			return "", "", beforeMediaSave(&GIFRejection{Stage: "document transfer (wrong_gif_file)"})
		}

		if IsDocumentFormatRejected(&uploadResp.UploadError) {
			return "", "", documentTransferFailure(&uploadResp.UploadError)
		}

		return "", "", documentTransferFailure(fmt.Errorf("VK rejected document transfer (code %d)", uploadResp.Code))
	}

	if strings.TrimSpace(uploadResp.File) == "" {
		return "", "", documentTransferFailure(errors.New("VK returned no preliminary document receipt"))
	}

	saveBuilder := params.NewDocsSaveBuilder()
	saveBuilder.File(uploadResp.File)
	saveBuilder.Title(fileName)

	var checkpoint *documentRequest
	if store, ok := ctx.Value(documentCheckpointKey{}).(documentCheckpoint); ok {
		checkpoint = &documentRequest{store: store, state: &DocumentSaveState{
			File: uploadResp.File, Title: fileName, Hash: fmt.Sprintf("%x", sha256.Sum256(fileBytes)), Size: len(fileBytes),
		}}
		ctx = context.WithValue(ctx, documentRequestKey{}, checkpoint)
	}

	docs, err := c.api.DocsSave(saveBuilder.Params.WithContext(ctx))
	if err != nil {
		if checkpoint != nil && checkpoint.state.Stage != "" {
			err = errors.Join(err, ErrDocumentSaveUnresolved)
		}

		return "", "", fmt.Errorf("failed to save document: %w", err)
	}

	if docs.Doc.ID == 0 {
		return "", "", errors.New("no document saved")
	}

	if checkpoint != nil {
		if err := checkpointDocumentReceipt(ctx, checkpoint, docs.Doc.OwnerID, docs.Doc.ID); err != nil {
			return "", "", err
		}
	}

	attachmentType := "doc"
	attachmentID := fmt.Sprintf("%d_%d", docs.Doc.OwnerID, docs.Doc.ID)

	c.log.Info("Document uploaded to VK",
		"attachment", attachmentID, "has_access_key", docs.Doc.AccessKey != "")

	if keepAccessKey && docs.Doc.AccessKey != "" {
		if !documentAccessKey.MatchString(docs.Doc.AccessKey) {
			return "", "", errors.New("VK returned an invalid document access key")
		}
		attachmentID += "_" + docs.Doc.AccessKey
	}

	return attachmentType, attachmentID, nil
}

func (c *Client) CreateComment(ctx context.Context, groupID, postID, replyToCommentID int64, text, guid string, attachments ...string) (int64, error) {
	builder := params.NewWallCreateCommentBuilder()
	builder.OwnerID(int(-groupID))
	builder.PostID(int(postID))
	builder.Message(text)
	builder.FromGroup(int(groupID))

	if replyToCommentID > 0 {
		builder.ReplyToComment(int(replyToCommentID))
	}

	if len(attachments) > 0 {
		builder.Attachments(keyedCommentPhotos(ctx, attachments))
	}

	if guid != "" {
		builder.GUID(guid)
	}

	response, err := c.api.WallCreateComment(builder.Params.WithContext(ctx))
	if savedParent, _ := ctx.Value(deletedReplyFallbackKey{}).(int64); replyToCommentID > 0 && savedParent == replyToCommentID && errors.Is(err, errReplyParentParameter) {
		_, parentErr := c.readComment(ctx, groupID, postID, replyToCommentID)
		canFallback := errors.Is(parentErr, errDeletedReplyParent)
		if errors.Is(parentErr, errReplyParentAccess) {
			// Отказ чтения родителя не подтверждает удаление. Отдельно проверяем право группы комментировать этот пост.
			post, postErr := c.ReadAutoWallPost(ctx, groupID, postID)
			canFallback = postErr == nil && post != nil && bool(post.Comments.GroupsCanPost)
		}

		if canFallback {
			// Повторяем только отклонённую публикацию с тем же GUID и без недоступного родителя.
			delete(builder.Params, "reply_to_comment")
			response, err = c.api.WallCreateComment(builder.Params.WithContext(ctx))
		}
	}

	if err != nil {
		return 0, fmt.Errorf("failed to create comment: %w", err)
	}

	if response.CommentID <= 0 {
		return 0, errors.New("VK returned no published comment ID")
	}

	return int64(response.CommentID), nil
}

// CreatePoll создаёт опрос в сообществе и возвращает вложение вида poll{owner}_{id}.
func (c *Client) CreatePoll(ctx context.Context, groupID int64, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) (string, error) {
	answers, err := json.Marshal(options)
	if err != nil {
		return "", fmt.Errorf("failed to encode poll answers: %w", err)
	}

	builder := params.NewPollsCreateBuilder()
	builder.OwnerID(int(-groupID))
	builder.Question(question)
	builder.AddAnswers(string(answers))
	builder.IsMultiple(multiple)
	builder.IsAnonymous(anonymous)

	if disableRevoting {
		builder.Params["disable_unvote"] = true
	}

	if endDate > 0 {
		builder.Params["end_date"] = endDate
	}

	poll, err := c.api.PollsCreate(builder.Params.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("failed to create poll: %w", err)
	}

	if poll.ID <= 0 || poll.OwnerID != int(-groupID) {
		return "", errors.New("VK did not confirm a poll ID in the target community")
	}

	attachment := fmt.Sprintf("poll%d_%d", poll.OwnerID, poll.ID)
	c.log.Info("Poll created in VK", "attachment", attachment)

	return attachment, nil
}

// CheckWallUpload проверяет, что токен позволяет загружать фото на стену сообщества.
// Токен сообщества для этого не подходит — нужен пользовательский токен администратора.
func (c *Client) CheckWallUpload(ctx context.Context, groupID int64) error {
	builder := params.NewPhotosGetWallUploadServerBuilder()
	builder.GroupID(int(groupID))

	if _, err := c.api.PhotosGetWallUploadServer(builder.Params.WithContext(ctx)); err != nil {
		if errors.Is(err, api.ErrGroupAuth) {
			return fmt.Errorf("VK token is a community token, but a user token of a community admin is required (run ./vk_auth): %w", err)
		}

		return fmt.Errorf("VK token cannot upload photos to group %d wall: %w", groupID, err)
	}

	return nil
}

func (c *Client) GetGroupInfo(ctx context.Context, groupID int64) error {
	builder := params.NewGroupsGetByIDBuilder()
	builder.GroupID(fmt.Sprintf("%d", groupID))

	groups, err := c.api.GroupsGetByID(builder.Params.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("failed to get group info: %w", err)
	}

	if len(groups.Groups) == 0 {
		return errors.New("group not found")
	}

	c.log.Info("VK group info",
		"group_id", groupID,
		"name", groups.Groups[0].Name)

	return nil
}

func (c *Client) CheckWallPost(ctx context.Context, groupID, postID int64) error {
	ref := fmt.Sprintf("-%d_%d", groupID, postID)
	response, err := c.api.WallGetByID(api.Params{"posts": ref}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("get VK wall post %s: %w", ref, err)
	}

	for _, post := range response.Items {
		if int64(post.OwnerID) == -groupID && int64(post.ID) == postID && !post.IsDeleted {
			return nil
		}
	}

	return fmt.Errorf("VK wall post %s was not found", ref)
}
