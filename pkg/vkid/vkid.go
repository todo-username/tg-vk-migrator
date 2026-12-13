// Package vkid реализует авторизацию VK ID (OAuth 2.1, Authorization Code Flow + PKCE) и автоматическое обновление пользовательского токена.
//
// Access token VK ID живёт около часа, refresh token — около 180 дней и одноразовый:
// при каждом обновлении выдаётся новый, поэтому файл токена перезаписывается после каждого refresh.
package vkid

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Адреса VK ID (переменные — для подмены в тестах).
var (
	AuthorizeURL = "https://id.vk.com/authorize"
	TokenURL     = "https://id.vk.com/oauth2/auth"
)

const (
	// DefaultScope — права, нужные мигратору.
	// Их же нужно включить в настройках приложения VK ID (раздел «Доступы»).
	DefaultScope = "wall photos video docs groups"

	refreshBefore = 5 * time.Minute
)

type Token struct {
	ClientID     string    `json:"client_id"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	DeviceID     string    `json:"device_id"`
	UserID       int64     `json:"user_id"`
	Scope        string    `json:"scope"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	UserID           int64  `json:"user_id"`
	State            string `json:"state"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// RandomString возвращает криптостойкую строку из символов [A-Za-z0-9_-].
func RandomString(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(buf)[:n], nil
}

func CodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func BuildAuthURL(clientID, redirectURI, scope, state, codeChallenge string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", scope)
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")

	return AuthorizeURL + "?" + q.Encode()
}

func Exchange(ctx context.Context, httpClient *http.Client, clientID, redirectURI, code, codeVerifier, deviceID, state string) (*Token, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", codeVerifier)
	form.Set("client_id", clientID)
	form.Set("device_id", deviceID)
	form.Set("redirect_uri", redirectURI)
	form.Set("state", state)

	resp, err := postToken(ctx, httpClient, form, state)
	if err != nil {
		return nil, err
	}

	return &Token{
		ClientID:     clientID,
		AccessToken:  resp.AccessToken,
		RefreshToken: resp.RefreshToken,
		DeviceID:     deviceID,
		UserID:       resp.UserID,
		Scope:        resp.Scope,
		ExpiresAt:    expiresAt(resp.ExpiresIn),
	}, nil
}

func Refresh(ctx context.Context, httpClient *http.Client, t *Token) (*Token, error) {
	state, err := RandomString(32)
	if err != nil {
		return nil, err
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", t.RefreshToken)
	form.Set("client_id", t.ClientID)
	form.Set("device_id", t.DeviceID)
	form.Set("state", state)

	resp, err := postToken(ctx, httpClient, form, state)
	if err != nil {
		return nil, err
	}

	nt := *t
	nt.AccessToken = resp.AccessToken

	if resp.RefreshToken != "" {
		nt.RefreshToken = resp.RefreshToken
	}

	if resp.Scope != "" {
		nt.Scope = resp.Scope
	}

	if resp.UserID != 0 {
		nt.UserID = resp.UserID
	}
	nt.ExpiresAt = expiresAt(resp.ExpiresIn)

	return &nt, nil
}

func expiresAt(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		expiresIn = 3600
	}

	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

func postToken(ctx context.Context, httpClient *http.Client, form url.Values, state string) (*tokenResponse, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vk id token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("vk id token response: %w", err)
	}

	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("vk id token response (status %d): %s", resp.StatusCode, truncate(string(body), 300))
	}

	if tr.Error != "" {
		return nil, fmt.Errorf("vk id: %s: %s", tr.Error, tr.ErrorDescription)
	}

	if tr.AccessToken == "" {
		return nil, fmt.Errorf("vk id: empty access_token (status %d)", resp.StatusCode)
	}

	if tr.State != "" && tr.State != state {
		return nil, errors.New("vk id: state mismatch in token response")
	}

	return &tr, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "..."
}

func LoadToken(path string) (*Token, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var t Token
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("invalid token file %s: %w", path, err)
	}

	if t.RefreshToken == "" || t.ClientID == "" || t.DeviceID == "" {
		return nil, fmt.Errorf("token file %s is incomplete: run ./vk_auth again", path)
	}

	return &t, nil
}

// SaveToken атомарно записывает токен в файл с правами 0600.
func SaveToken(path string, t *Token) error {
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".vk_token_*.tmp")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()

		return err
	}

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// TokenSource выдаёт действующий access token и обновляет его при необходимости.
type TokenSource struct {
	path       string
	httpClient *http.Client

	mu    sync.Mutex
	token *Token
}

func NewTokenSource(path string) (*TokenSource, error) {
	t, err := LoadToken(path)
	if err != nil {
		return nil, err
	}

	return &TokenSource{
		path:       path,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		token:      t,
	}, nil
}

func (s *TokenSource) UserID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.token.UserID
}

func (s *TokenSource) AccessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if time.Until(s.token.ExpiresAt) > refreshBefore {
		return s.token.AccessToken, nil
	}

	if err := s.refreshLocked(ctx); err != nil {
		return "", err
	}

	return s.token.AccessToken, nil
}

// ForceRefresh обновляет токен, даже если срок его действия не истёк (например, VK ответил «user authorization failed»).
// Токен, отличный от failedToken, считается уже обновлённым другим запросом.
func (s *TokenSource) ForceRefresh(ctx context.Context, failedToken string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token.AccessToken != failedToken {
		return s.token.AccessToken, nil
	}

	if err := s.refreshLocked(ctx); err != nil {
		return "", err
	}

	return s.token.AccessToken, nil
}

// RefreshExisting обновляет сохранённую авторизацию VK ID независимо от срока её действия.
func (s *TokenSource) RefreshExisting(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if id, _ := s.token.VKIDIdentity(s.token.AccessToken); id == 0 {
		return errors.New("original VK ID identity unavailable")
	}

	return s.refreshLocked(ctx)
}

func (s *TokenSource) refreshLocked(ctx context.Context) error {
	// Файл мог обновить другой процесс (например, повторный запуск vk_auth): refresh token одноразовый, поэтому берём самый свежий.
	if fileToken, err := LoadToken(s.path); err == nil && fileToken.RefreshToken != s.token.RefreshToken {
		if fileToken.UserID != s.token.UserID || fileToken.ClientID != s.token.ClientID || fileToken.DeviceID != s.token.DeviceID {
			return errors.New("VK ID identity changed in token file")
		}

		s.token = fileToken

		if time.Until(s.token.ExpiresAt) > refreshBefore {
			return nil
		}
	}

	nt, err := Refresh(ctx, s.httpClient, s.token)
	if err != nil {
		return fmt.Errorf("failed to refresh VK token (run ./vk_auth again if this persists): %w", err)
	}

	if nt.UserID != s.token.UserID {
		return errors.New("VK ID returned a different user during refresh")
	}

	// Старый refresh token уже недействителен, поэтому новый используем в любом случае.
	s.token = nt

	if err := SaveToken(s.path, nt); err != nil {
		// Без сохранения после перезапуска придётся авторизоваться заново.
		return fmt.Errorf("VK token refreshed but not saved to %s: %w", s.path, err)
	}

	return nil
}

// VKIDIdentity связывает выданный токен с авторизацией даже при одновременном обновлении источника.
func (s *TokenSource) VKIDIdentity(access string) (int64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.token.VKIDIdentity(access)
}

func (t *Token) VKIDIdentity(access string) (int64, string) {
	if access == "" || access != t.AccessToken || t.UserID <= 0 || t.ClientID == "" || t.DeviceID == "" {
		return 0, ""
	}

	return t.UserID, fmt.Sprintf("%x", sha256.Sum256([]byte(t.ClientID+"\x00"+t.DeviceID)))
}
