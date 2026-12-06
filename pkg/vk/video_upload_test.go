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

func TestMediaUploadDoesNotAllocateAnotherFileSizedBuffer(t *testing.T) {
	for _, tc := range []struct{ name, method, response string }{
		{"video", "/method/video.save", `{"response":{"upload_url":"https://upload.example/video","owner_id":-9,"video_id":42}}`},
		{"document", "/method/docs.getWallUploadServer", `{"response":{"upload_url":"https://upload.example/document"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testMediaUploadAllocation(t, tc.name, tc.method, tc.response)
		})
	}
}

func testMediaUploadAllocation(t *testing.T, kind, method, response string) {
	// Arrange
	payload := bytes.Repeat([]byte{0x5a}, 8<<20)
	limiter := ratelimiter.New(1_000_000)
	t.Cleanup(limiter.Stop)
	client := NewClient(StaticToken("fixture"), limiter, logger.NewLogger())
	client.api.Client = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != method {
			t.Errorf("unexpected API method: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	client.httpClient = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.ContentLength <= int64(len(payload)) || req.ContentLength > int64(len(payload)+4096) {
			t.Errorf("multipart Content-Length = %d, payload = %d", req.ContentLength, len(payload))
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})}

	upload := client.UploadVideo
	if kind == "document" {
		upload = client.UploadDocument
	}
	// Act
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			_, _, err := upload(t.Context(), 9, payload, "video.mp4")
			if err == nil || !strings.Contains(err.Error(), "503") {
				t.Errorf("upload error = %v, want HTTP 503", err)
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
