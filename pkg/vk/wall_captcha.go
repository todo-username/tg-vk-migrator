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

func (r *wallEditRequest) prepare(method, token string, params api.Params) error {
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

	r.hash = hash
	r.sentAt = time.Now()
	sent := r.state
	sent.TokenHash = hash
	sent.Stage, sent.Challenge, sent.SID = "sent", DocumentBrowserChallenge{}, ""

	return r.save(sent)
}

func (r *wallEditRequest) capture(challenge *CaptchaError) error {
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
	if _, err := r.state.BrowserChallenge(); err != nil && time.Now().Before(until) {
		r.state.Stage = "unsupported"
	}

	r.state.TokenHash = r.hash

	return errors.Join(challenge, r.save(r.state))
}

func (c *Client) VerifyWallCredential(ctx context.Context, state WallEditState) error {
	token, err := c.tokens.AccessToken(ctx)
	if err != nil || token == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != state.TokenHash {
		return errors.New("original VK credential unavailable; historical edit remains blocked")
	}

	return nil
}
