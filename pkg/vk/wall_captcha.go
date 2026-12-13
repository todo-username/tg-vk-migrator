package vk

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
)

var ErrWallCaptchaUnsupported = errors.New("unsupported VK CAPTCHA; historical edits remain blocked")

// WallEditState хранится только в зашифрованном журнале. Ответ пользователя не сохраняется.
type WallEditState struct {
	Method, Stage, TokenHash, SID string
	UserID                        int64
	Application                   string
	Challenge                     DocumentBrowserChallenge
}

func (WallEditState) String() string   { return "VK wall edit (private details omitted)" }
func (WallEditState) GoString() string { return "VK wall edit (private details omitted)" }

func (s WallEditState) BrowserChallenge() (DocumentBrowserChallenge, error) {
	if s.Method != "wall.edit" && s.Method != "wall.editComment" {
		return DocumentBrowserChallenge{}, errors.New("unsupported VK edit method")
	}

	c := s.Challenge
	if s.Stage == "captcha" && c.RedirectURI == "" && time.Now().Before(c.Until) &&
		hasImageCaptcha(DocumentSaveState{SID: s.SID, Image: c.Image}) {
		return DocumentBrowserChallenge{Method: s.Method, Image: c.Image, Until: c.Until}, nil
	}

	state := DocumentSaveState{Stage: s.Stage, RedirectURI: c.RedirectURI, RemixID: c.RemixID,
		ContentType: c.ContentType, ChallengeUntil: c.Until, Subcode: c.Subcode}
	challenge, err := state.BrowserChallenge()
	if err != nil {
		return DocumentBrowserChallenge{}, errors.New("unsupported or expired VK wall CAPTCHA")
	}

	challenge.Method = s.Method

	return challenge, nil
}

type wallEditKey struct{}
type wallEditRequest struct {
	state  WallEditState
	proof  string
	hash   string
	save   func(WallEditState) error
	sentAt time.Time
	wire   captchaWire
}

func WithWallEditCheckpoint(ctx context.Context, state WallEditState, proof string, save func(WallEditState) error) context.Context {
	return context.WithValue(ctx, wallEditKey{}, &wallEditRequest{state: state, proof: proof, save: save})
}

func wallEditWire(req *http.Request) *captchaWire {
	edit, _ := req.Context().Value(wallEditKey{}).(*wallEditRequest)
	if edit == nil || req.Method != http.MethodPost || req.URL.Path != "/method/"+edit.state.Method {
		return nil
	}

	return &edit.wire
}

func (r *wallEditRequest) prepare(method, token string, params api.Params, tokens TokenProvider) error {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	if method != r.state.Method || r.save == nil || (r.state.TokenHash != "" && hash != r.state.TokenHash) {
		return errors.New("VK wall edit method or credential changed")
	}

	if r.proof != "" {
		challenge, err := r.state.BrowserChallenge()
		if err != nil || strings.TrimSpace(r.proof) == "" || !r.sentAt.IsZero() {
			return errors.New("invalid or consumed VK wall confirmation")
		}

		if challenge.Image != "" {
			params.CaptchaSID(r.state.SID).CaptchaKey(r.proof)
		} else {
			params["success_token"], params["remixstlid"] = r.proof, challenge.RemixID
		}
	}

	if r.state.TokenHash == "" {
		r.state.UserID, r.state.Application = wallIdentity(tokens, token)
	}

	r.hash = hash
	r.sentAt = time.Now()
	sent := r.state
	sent.TokenHash = hash
	sent.Stage, sent.Challenge, sent.SID = "sent", DocumentBrowserChallenge{}, ""

	return r.save(sent)
}

func (c *Client) captureWallCaptcha(r *wallEditRequest, challenge *CaptchaError) error {
	// checkCaptchaError проверяет заголовки раньше redirect_uri даже при наличии обоих вариантов.
	kind := "unknown"
	switch {
	case r.wire.required && r.wire.hasURL:
		kind = "type_2"
	case challenge.RedirectURI != "":
		kind = "type_1"
	}

	stage := "api_error_14"
	if r.proof != "" {
		stage = "confirmation_error_14"
	}

	c.log.Warn("VK CAPTCHA", "stage", stage, "method", challenge.Method,
		"x_challenge", r.wire.hasChallenge, "x_challenge_url", r.wire.hasURL, "x_trace_id", r.wire.hasTrace,
		"challenge_type", kind, "challenge_required", r.wire.required, "has_redirect", challenge.RedirectURI != "",
		"valid_remix", validCaptchaRemixID(r.wire.remixID), "has_session", captchaSession(challenge.RedirectURI) != "",
		"json", r.wire.contentType == "application/json")

	until := r.sentAt.Add(5 * time.Minute)
	prior := r.state.Challenge
	session := captchaSession(prior.RedirectURI)
	if session != "" && session == captchaSession(challenge.RedirectURI) ||
		prior.RedirectURI == "" && r.state.SID != "" && r.state.SID == challenge.SID {
		until = prior.Until
	}

	r.state.Stage, r.state.SID = "captcha", challenge.SID
	r.state.Challenge = DocumentBrowserChallenge{Image: challenge.Image, RedirectURI: challenge.RedirectURI, RemixID: r.wire.remixID,
		ContentType: r.wire.contentType, Subcode: challenge.Subcode, Until: until}

	// Виджет type_2 для api.vk.com требует загрузки с корневого vk.com, запрещённой текущей frame-src.
	if _, err := r.state.BrowserChallenge(); kind == "type_2" || err != nil && time.Now().Before(until) {
		r.state.Stage = "unsupported"
	}

	r.state.TokenHash = r.hash

	return errors.Join(challenge, r.save(r.state))
}

func wallIdentity(tokens TokenProvider, access string) (int64, string) {
	source, ok := tokens.(interface{ VKIDIdentity(string) (int64, string) })
	if !ok {
		return 0, ""
	}

	return source.VKIDIdentity(access)
}

// Проверка старой записи по точному хешу не требует обращения к VK даже после истечения токена.
func (c *Client) BindWallCredential(ctx context.Context, state *WallEditState) error {
	token, err := c.tokens.AccessToken(ctx)
	if err != nil || token == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != state.TokenHash ||
		state.UserID != 0 || state.Application != "" {
		return errors.New("binding requires an unbound journal and its exact original VK ID token")
	}

	id, app := wallIdentity(c.tokens, token)
	if id <= 0 || app == "" {
		return errors.New("original VK ID identity unavailable")
	}

	state.UserID, state.Application = id, app

	return nil
}

// Смена токена допускается только для сверки или явно запрошенной новой попытки без старого ответа CAPTCHA.
func (c *Client) VerifyWallCredential(ctx context.Context, state *WallEditState, action string) error {
	token, err := c.tokens.AccessToken(ctx)
	if err != nil || token == "" {
		return errors.New("VK credential unavailable")
	}

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	if hash == state.TokenHash {
		if action == "renew" {
			return errors.New("renew requires a refreshed VK ID token")
		}

		return nil
	}

	id, app := wallIdentity(c.tokens, token)
	if (action != "check" && action != "renew") || id <= 0 || app == "" || id != state.UserID || app != state.Application {
		return errors.New("VK credential changed; verify original account and application")
	}

	users, err := c.api.UsersGet(api.Params{}.WithContext(ctx))
	if err != nil || len(users) != 1 || int64(users[0].ID) != id {
		return errors.New("VK did not confirm the original account")
	}

	if action == "renew" {
		*state = WallEditState{Method: state.Method, TokenHash: hash, UserID: id, Application: app}
	}

	return nil
}
