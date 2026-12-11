package vk

import (
	"errors"
	"net/http"
	"strconv"
	"time"
)

type rateLimitTransport struct {
	next http.RoundTripper
}

type httpRateLimitError struct {
	retryAfter time.Duration
}

func (e *httpRateLimitError) Error() string { return "VK returned HTTP 429" }

func (t rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && req.Context().Value(noWallDeleteRedirect{}) != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()

		return nil, errors.New("unexpected VK wall.delete redirect")
	}

	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && documentSaveRequest(req) != nil {
		resp.Body.Close()

		return nil, errors.New("unexpected VK docs.save redirect")
	}

	if resp.StatusCode != http.StatusTooManyRequests {
		if err := readDocumentCaptchaResponse(req, resp); err != nil {
			return nil, err
		}

		return resp, nil
	}

	resp.Body.Close()
	var delay time.Duration
	retryAfter := resp.Header.Get("Retry-After")

	if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
		delay = time.Duration(min(seconds, 86400)) * time.Second
	} else if until, err := http.ParseTime(retryAfter); err == nil {
		delay = time.Until(until)
	}

	return nil, &httpRateLimitError{retryAfter: delay}
}
