package vk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

var (
	ErrWallVideoMissing    = errors.New("VK did not return this video; access and existence are unconfirmed")
	errWallVideoAmbiguous  = errors.New("VK returned an ambiguous video identity")
	ErrWallVideoDeleted    = errors.New("VK explicitly reports the video deleted")
	ErrWallVideoRestricted = errors.New("VK reports a restriction on video playback")
	ErrWallVideoProcessing = errors.New("VK is processing the video")
	ErrWallVideoUnverified = errors.New("VK returned no evidence of video playback")
)

type wallVideoReadContextKey struct{}

type wallVideo struct {
	object.VideoVideo
	Converting  object.BaseBoolInt  `json:"converting"`
	IsDeleted   object.BaseBoolInt  `json:"is_deleted"`
	CanPlay     *object.BaseBoolInt `json:"can_play"`
	Restriction *struct {
		object.VideoRestriction
		CanPlay *object.BaseBoolInt `json:"can_play"`
	} `json:"restriction"`
}

// WallVideoIdentity возвращает ID без ключа, пригодный для сравнения и журналирования.
func WallVideoIdentity(ref string) string {
	id := repairIdentity(ref)
	if strings.HasPrefix(id, "video") && repairAttachmentID.MatchString(id) {
		return id
	}

	return ""
}

func (c *Client) readWallVideo(ctx context.Context, ref string) (string, error) {
	id := WallVideoIdentity(ref)
	if id == "" || strings.ContainsAny(ref, ", \r\n\t") {
		return "", errors.New("invalid VK wall video reference")
	}

	var response struct{ Items []wallVideo }
	args := api.Params{"videos": strings.TrimPrefix(ref, "video")}
	if err := c.api.RequestUnmarshal("video.get", &response, args.WithContext(context.WithValue(ctx, wallVideoReadContextKey{}, true)), api.Params{"extended": false}); err != nil {
		return "", fmt.Errorf("check %s: %w", id, err)
	}

	if response.Items != nil && len(response.Items) == 0 {
		return "", ErrWallVideoMissing
	}
	if len(response.Items) != 1 || response.Items[0].ToAttachment() != id {
		return "", errWallVideoAmbiguous
	}

	item := response.Items[0]
	switch {
	case bool(item.IsDeleted) || wallVideoRestrictionReportsDeletion(item):
		return "", ErrWallVideoDeleted
	case item.ContentRestricted != 0 || item.ContentRestrictedMessage != "" ||
		item.Restriction != nil && (item.Restriction.CanPlay == nil || !bool(*item.Restriction.CanPlay)):
		return "", ErrWallVideoRestricted
	case item.Processing != 0 || bool(item.Converting) || bool(item.Upcoming):
		return "", ErrWallVideoProcessing
	case item.CanPlay != nil && !bool(*item.CanPlay):
		return "", ErrWallVideoRestricted
	}

	// Превью и длительность отдельно не подтверждают готовность. Плеер означает доступность по данным API для текущего токена.
	if strings.TrimSpace(item.Player) == "" && !wallVideoHasStream(item.Files) && item.CanPlay == nil {
		if bool(item.IsPrivate) || item.Restriction != nil {
			return "", ErrWallVideoRestricted
		}

		return "", ErrWallVideoUnverified
	}
	if item.AccessKey != "" {
		return id + "_" + item.AccessKey, nil
	}

	return ref, nil
}

func wallVideoRestrictionReportsDeletion(item wallVideo) bool {
	if item.ContentRestricted != 1 || item.Processing != 0 || bool(item.Converting) || bool(item.Upcoming) ||
		(item.Restriction != nil && item.Restriction.CanPlay != nil && bool(*item.Restriction.CanPlay)) ||
		(item.CanPlay != nil && bool(*item.CanPlay)) ||
		strings.TrimSpace(item.Player) != "" || wallVideoHasStream(item.Files) {
		return false
	}

	// В ответах без is_deleted сверяем точные сообщения VK и отклоняем несовпадающие причины ограничения.
	messages := []string{item.ContentRestrictedMessage}
	if item.Restriction != nil {
		messages = append(messages, item.Restriction.Title, item.Restriction.Text)
	}

	deleted := false
	for _, message := range messages {
		switch message {
		case "":
		case "Видео удалено", "Это видео удалено":
			deleted = true
		default:
			return false
		}
	}

	return deleted
}

// CheckWallVideo сверяет сохранённый ID. При wait временные состояния ожидаются в общем ограниченном окне.
func (c *Client) CheckWallVideo(ctx context.Context, ref string, wait bool) (string, error) {
	if !wait {
		return c.readWallVideo(ctx, ref)
	}

	return c.waitWallVideo(ctx, ref, 60*time.Second, 4*time.Second)
}

func (c *Client) waitWallVideo(ctx context.Context, ref string, limit, interval time.Duration) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	for {
		result, err := c.readWallVideo(waitCtx, ref)
		if err == nil || !retryWallVideoCheck(err) {
			return result, err
		}

		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()

			return "", errors.Join(err, waitCtx.Err())
		case <-timer.C:
		}
	}
}

func retryWallVideoCheck(err error) bool {
	return errors.Is(err, ErrWallVideoMissing) || errors.Is(err, ErrWallVideoProcessing) ||
		errors.Is(err, ErrWallVideoUnverified) || errors.Is(err, errVKTransport) ||
		errors.Is(err, api.ErrTooMany) || errors.Is(err, api.ErrUnknown) || errors.Is(err, api.ErrServer) ||
		errors.Is(err, context.DeadlineExceeded)
}

func wallVideoHasStream(files object.VideoVideoFiles) bool {
	return files.HLS != "" || files.DashUni != "" || files.DashSep != "" || files.DashWebm != "" || files.External != "" ||
		files.Mp4_240 != "" || files.Mp4_360 != "" || files.Mp4_480 != "" || files.Mp4_720 != "" ||
		files.Mp4_1080 != "" || files.Mp4_1440 != "" || files.Mp4_2160 != "" || files.Live != ""
}
