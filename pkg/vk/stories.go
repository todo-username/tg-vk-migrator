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

func (c *Client) UploadStoryMedia(ctx context.Context, groupID int64, data []byte, video bool) (string, error) {
	params := api.Params{"group_id": groupID, "add_to_news": true}
	field, name := "file", "story.jpg"
	var url string
	if video {
		response, err := c.api.StoriesGetVideoUploadServer(params.WithContext(ctx))
		if err != nil {
			return "", beforeMediaSave(fmt.Errorf("get VK video story upload server: %w", err))
		}

		url = response.UploadURL
		field, name = "video_file", "story.mp4"
	} else {
		response, err := c.api.StoriesGetPhotoUploadServer(params.WithContext(ctx))
		if err != nil {
			return "", beforeMediaSave(fmt.Errorf("get VK photo story upload server: %w", err))
		}
		url = response.UploadURL
	}

	if url == "" {
		return "", beforeMediaSave(errors.New("VK returned no story upload URL"))
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, name)
	if err != nil {
		return "", err
	}

	if _, err := part.Write(data); err != nil {
		return "", err
	}

	if err := writer.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return "", beforeMediaSave(uploadTransportError(err))
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", beforeMediaSave(uploadTransportError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", beforeMediaSave(fmt.Errorf("VK story upload returned HTTP %d", resp.StatusCode))
	}

	var result struct {
		UploadResult string `json:"upload_result"`
		Response     struct {
			UploadResult string `json:"upload_result"`
		} `json:"response"`
		Code int `json:"error_code"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", beforeMediaSave(fmt.Errorf("decode VK story transfer response: %w", uploadTransportError(err)))
	}

	if result.Response.UploadResult != "" {
		return result.Response.UploadResult, nil
	}

	if result.UploadResult != "" {
		return result.UploadResult, nil
	}

	return "", beforeMediaSave(fmt.Errorf("VK returned no story upload result (code %d)", result.Code))
}

func (c *Client) PublishStory(ctx context.Context, groupID int64, uploadResult string) (int64, error) {
	response, err := c.api.StoriesSave(api.Params{"upload_results": uploadResult}.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("publish VK story: %w", err)
	}

	for _, story := range response.Items {
		if story.OwnerID == int(-groupID) && story.ID > 0 {
			return int64(story.ID), nil
		}
	}

	return 0, fmt.Errorf("VK did not confirm publication in group %d", groupID)
}
