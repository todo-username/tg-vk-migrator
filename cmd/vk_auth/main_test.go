package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestCallbackReturnsAuthorizationParametersOnLoopback(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	results := make(chan callback, 1)
	url := "http://" + address + "/callback"
	server := startCallbackServer(url, results)
	if server == nil {
		t.Fatal("callback server did not start")
	}
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"?code=synthetic&state=state&device_id=device", nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)

	select {
	case received := <-results:
		if res.StatusCode != http.StatusOK || received.err != nil || received.code != "synthetic" ||
			received.state != "state" || received.deviceID != "device" {
			t.Fatal("callback did not return the synthetic authorization parameters")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
