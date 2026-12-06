package vk

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func TestUploadVideoDoesNotAllocateAnotherFileSizedBuffer(t *testing.T) {
	// Arrange
	payload := bytes.Repeat([]byte{0x5a}, 8<<20)
	limiter := ratelimiter.New(1_000_000)
	t.Cleanup(limiter.Stop)
	client := NewClient(StaticToken("fixture"), limiter, logger.NewLogger())
	client.api.Client = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/method/video.save" {
			t.Errorf("unexpected API method: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(
			`{"response":{"upload_url":"https://upload.example/video","owner_id":-9,"video_id":42}}`))}, nil
	})}
	client.httpClient = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.ContentLength <= int64(len(payload)) || req.ContentLength > int64(len(payload)+4096) {
			t.Errorf("multipart Content-Length = %d, payload = %d", req.ContentLength, len(payload))
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})}

	// Act
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			_, _, err := client.UploadVideo(t.Context(), 9, payload, "video.mp4")
			if err == nil || !strings.Contains(err.Error(), "status: 503") {
				t.Errorf("UploadVideo error = %v, want HTTP 503", err)
				return
			}
		}
	})

	// Assert
	got := result.AllocedBytesPerOp()
	t.Logf("multipart upload allocated %d bytes for a %d-byte file", got, len(payload))
	if got >= int64(len(payload)/2) {
		t.Fatalf("multipart upload allocated %d bytes for a %d-byte file", got, len(payload))
	}
}
