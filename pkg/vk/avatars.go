package vk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"

	"github.com/SevereCloud/vksdk/v3/api"
)

func (c *Client) SetGroupAvatar(ctx context.Context, groupID int64, image []byte) error {
	server, err := c.api.PhotosGetOwnerPhotoUploadServer(api.Params{"owner_id": -groupID}.WithContext(ctx))
	if err != nil {
		return err
	}

	var uploaded struct {
		Server int    `json:"server"`
		Photo  string `json:"photo"`
		Hash   string `json:"hash"`
	}
	if err := c.uploadAvatar(ctx, server.UploadURL, "photo", image, &uploaded); err != nil {
		return err
	}

	if uploaded.Photo == "" || uploaded.Hash == "" {
		return errors.New("VK returned no group avatar upload data")
	}

	saved, err := c.api.PhotosSaveOwnerPhoto(api.Params{
		"server": uploaded.Server, "photo": uploaded.Photo, "hash": uploaded.Hash,
	}.WithContext(ctx))
	if err != nil {
		return err
	}

	if saved.Saved == 0 && saved.PhotoHash == "" {
		return errors.New("VK did not confirm the group avatar")
	}

	return nil
}

func (c *Client) SetChatAvatar(ctx context.Context, chatID int64, image []byte) error {
	server, err := c.api.PhotosGetChatUploadServer(api.Params{"chat_id": chatID}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("photos.getChatUploadServer: %w", err)
	}

	var uploaded struct {
		Response string `json:"response"`
	}
	if err := c.uploadAvatar(ctx, server.UploadURL, "file", image, &uploaded); err != nil {
		return fmt.Errorf("upload chat photo: %w", err)
	}

	if uploaded.Response == "" {
		return errors.New("VK returned no chat avatar upload data")
	}

	saved, err := c.api.MessagesSetChatPhoto(api.Params{"file": uploaded.Response}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("messages.setChatPhoto: %w", err)
	}

	if saved.MessageID == 0 && saved.Chat.ID != int(chatID) {
		return errors.New("VK did not confirm the chat avatar")
	}

	return nil
}

func (c *Client) uploadAvatar(ctx context.Context, url, field string, data []byte, result any) error {
	if url == "" {
		return errors.New("VK returned no avatar upload URL")
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, "avatar.jpg")
	if err != nil {
		return err
	}

	if _, err := part.Write(data); err != nil {
		return err
	}

	if err := writer.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return uploadTransportError(err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return uploadTransportError(err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("VK avatar upload returned HTTP %d", resp.StatusCode)
	}

	return json.NewDecoder(resp.Body).Decode(result)
}
