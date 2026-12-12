package vkid

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type userInfoTransport func(*http.Request) (*http.Response, error)

func (transport userInfoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestVerifyUser(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"user":{"user_id":"42"}}`, true},
		{`{"user":{"user_id":42}}`, true},
		{`{"user":{"user_id":"43"}}`, false},
		{`{"error":"private-error"}`, false},
	} {
		client := &http.Client{Transport: userInfoTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost || req.URL.Path != "/oauth2/user_info" ||
				req.URL.Query().Get("client_id") != "123" || req.URL.Query().Has("access_token") ||
				req.PostFormValue("access_token") != "fixture-token" {
				t.Fatal("wrong verification request")
			}

			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}

		err := VerifyUser(t.Context(), client, &Token{AccessToken: "fixture-token", ClientID: "123", UserID: 42})

		if (err == nil) != tc.ok || (err != nil && strings.Contains(err.Error(), "private-error")) {
			t.Fatalf("unexpected verification result: %v", err)
		}
	}
}
