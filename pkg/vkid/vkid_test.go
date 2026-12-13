package vkid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodeChallengeRFC7636(t *testing.T) {
	// Пример из приложения B к RFC 7636.
	got := CodeChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"; got != want {
		t.Fatalf("CodeChallenge = %q, want %q", got, want)
	}
}

func TestRandomString(t *testing.T) {
	s, err := RandomString(64)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`).MatchString(s) {
		t.Fatalf("недопустимая строка: %q", s)
	}
}

func TestBuildAuthURL(t *testing.T) {
	u, err := url.Parse(BuildAuthURL("123", "http://localhost:8765/callback", "wall photos", "st", "ch"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		q.Get("client_id") != "123" || q.Get("scope") != "wall photos" {
		t.Fatalf("неверные параметры: %v", q)
	}
}

func fakeVKID(t *testing.T, refreshCalls *int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		resp := map[string]any{"state": r.Form.Get("state"), "expires_in": 3600, "user_id": 42, "scope": "wall photos"}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "the-code" || r.Form.Get("code_verifier") == "" || r.Form.Get("device_id") != "dev" {
				resp = map[string]any{"error": "invalid_grant", "error_description": "bad code"}
			} else {
				resp["access_token"], resp["refresh_token"] = "access-1", "refresh-1"
			}
		case "refresh_token":
			n := atomic.AddInt32(refreshCalls, 1)
			if r.Form.Get("refresh_token") != "refresh-"+itoa(n) {
				resp = map[string]any{"error": "invalid_grant", "error_description": "refresh token reused"}
			} else {
				resp["access_token"], resp["refresh_token"] = "access-"+itoa(n+1), "refresh-"+itoa(n+1)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func itoa(n int32) string { return string(rune('0' + n)) }

func TestExchangeAndTokenSource(t *testing.T) {
	var refreshCalls int32
	srv := fakeVKID(t, &refreshCalls)
	defer srv.Close()
	TokenURL = srv.URL

	ctx := context.Background()

	if _, err := Exchange(ctx, nil, "app", "http://localhost/cb", "wrong", "v", "dev", "s"); err == nil {
		t.Fatal("ожидалась ошибка для неверного кода")
	}

	tok, err := Exchange(ctx, nil, "app", "http://localhost/cb", "the-code", "verifier", "dev", "s")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "access-1" || tok.UserID != 42 || tok.DeviceID != "dev" {
		t.Fatalf("неверный токен: %+v", tok)
	}

	path := filepath.Join(t.TempDir(), "vk_token.json")
	tok.ExpiresAt = time.Now().Add(-time.Minute)
	if err := SaveToken(path, tok); err != nil {
		t.Fatal(err)
	}

	ts, err := NewTokenSource(path)
	if err != nil {
		t.Fatal(err)
	}

	access, err := ts.AccessToken(ctx)
	if err != nil || access != "access-2" {
		t.Fatalf("AccessToken = %q, %v", access, err)
	}
	originalUser, originalApp := tok.VKIDIdentity(tok.AccessToken)
	currentUser, currentApp := ts.VKIDIdentity(access)
	staleUser, _ := ts.VKIDIdentity(tok.AccessToken)

	if originalUser != 42 || originalApp == "" || currentUser != originalUser || currentApp != originalApp || staleUser != 0 {
		t.Fatal("Нарушена привязка авторизации при обновлении токена")
	}

	saved, err := LoadToken(path)
	if err != nil || saved.RefreshToken != "refresh-2" {
		t.Fatalf("в файле не сохранён новый refresh token: %+v, %v", saved, err)
	}

	if access, _ := ts.AccessToken(ctx); access != "access-2" || atomic.LoadInt32(&refreshCalls) != 1 {
		t.Fatalf("лишнее обновление: %q, calls=%d", access, refreshCalls)
	}

	if access, _ := ts.ForceRefresh(ctx, "access-1"); access != "access-2" || atomic.LoadInt32(&refreshCalls) != 1 {
		t.Fatalf("ForceRefresh по старому токену: %q, calls=%d", access, refreshCalls)
	}
	if access, err := ts.ForceRefresh(ctx, "access-2"); err != nil || access != "access-3" {
		t.Fatalf("ForceRefresh = %q, %v", access, err)
	}
}

func TestRefreshExistingPreservesIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		user int64
		want string
	}{
		{"same user", 42, "rotated"},
		{"different user", 43, "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.Form.Get("refresh_token") != "original" || r.Form.Get("client_id") != "app" || r.Form.Get("device_id") != "dev" {
					t.Error("refresh must use the existing authorization")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "new-access", "refresh_token": "rotated", "user_id": tc.user, "state": r.Form.Get("state"),
				})
			}))
			defer server.Close()
			prev := TokenURL
			TokenURL = server.URL
			t.Cleanup(func() { TokenURL = prev })
			path := filepath.Join(t.TempDir(), "vk_token.json")
			if err := SaveToken(path, &Token{AccessToken: "access", RefreshToken: "original",
				UserID: 42, ClientID: "app", DeviceID: "dev", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			source, err := NewTokenSource(path)
			if err != nil {
				t.Fatal(err)
			}

			refreshErr := source.RefreshExisting(t.Context())

			saved, err := LoadToken(path)
			if err != nil {
				t.Fatal(err)
			}
			if (refreshErr == nil) != (tc.user == 42) || saved.UserID != 42 || saved.ClientID != "app" ||
				saved.DeviceID != "dev" || saved.RefreshToken != tc.want {
				t.Fatal("unexpected refresh result or saved identity")
			}
		})
	}
}
