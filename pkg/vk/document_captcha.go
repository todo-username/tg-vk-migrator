package vk

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
)

var ErrCaptchaRequired = errors.New("VK requires manual CAPTCHA")
var ErrDocumentSaveUnresolved = errors.New("VK document save is reserved for reconciliation")

type CaptchaError struct {
	Method      string
	SID         string           `json:"-"`
	Image       string           `json:"-"`
	RedirectURI string           `json:"-"`
	Subcode     api.ErrorSubtype `json:"-"`
}

func (*CaptchaError) Error() string     { return "VK API error 14: manual CAPTCHA required" }
func (*CaptchaError) GoString() string  { return "VK CAPTCHA (private details omitted)" }
func (*CaptchaError) Unwrap() error     { return ErrCaptchaRequired }
func (*CaptchaError) Is(err error) bool { return err == api.ErrCaptcha }

// DocumentSaveState предназначен только для зашифрованного хранилища операции.
type DocumentSaveState struct {
	File, Title, Hash, TokenHash string
	Size                         int
	Stage, SID, Image            string
	Owner, ID                    int
	RedirectURI                  string           `json:",omitempty"`
	Subcode                      api.ErrorSubtype `json:",omitempty"`
	RemixID, ContentType         string
	ChallengeUntil               time.Time
	RefreshUsed                  bool `json:",omitempty"`
}

func (DocumentSaveState) String() string   { return "VK document checkpoint (private details omitted)" }
func (DocumentSaveState) GoString() string { return "VK document checkpoint (private details omitted)" }

type documentCheckpointKey struct{}
type documentCheckpoint func(context.Context, DocumentSaveState) error
type documentRequestKey struct{}
type documentRequest struct {
	state                          *DocumentSaveState
	store                          documentCheckpoint
	sentAt, proofUntil, priorUntil time.Time
	refresh                        bool
	priorSession                   string
	captchaWire
}

func WithDocumentCheckpoint(ctx context.Context, store func(context.Context, DocumentSaveState) error) context.Context {
	return context.WithValue(ctx, documentCheckpointKey{}, documentCheckpoint(store))
}

func (c *Client) checkpointDocumentRequest(ctx context.Context, token string) error {
	req, _ := ctx.Value(documentRequestKey{}).(*documentRequest)
	if req == nil {
		return nil
	}

	if req.state.Stage == "receipt" || req.state.ID != 0 || req.state.Owner != 0 {
		return ErrDocumentSaveUnresolved
	}

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	if req.state.TokenHash != "" && hash != req.state.TokenHash {
		return errors.New("VK credential changed since document upload")
	}

	if !req.proofUntil.IsZero() && !time.Now().Before(req.proofUntil) {
		return errors.New("VK browser CAPTCHA has expired")
	}

	if req.refresh && (req.state.Stage != "captcha" || req.state.RefreshUsed) {
		return ErrDocumentSaveUnresolved
	}

	req.sentAt = time.Now()
	req.priorSession = captchaSession(req.state.RedirectURI)
	req.priorUntil = req.state.ChallengeUntil
	if req.refresh {
		req.state.RefreshUsed = true
	}
	req.state.TokenHash = hash
	req.state.Stage = "sent"
	req.state.SID, req.state.Image, req.state.RedirectURI, req.state.Subcode = "", "", "", 0
	req.state.RemixID, req.state.ContentType, req.state.ChallengeUntil = "", "", time.Time{}

	return req.store(ctx, *req.state)
}

func captureDocumentCaptcha(ctx context.Context, challenge *CaptchaError) error {
	req, _ := ctx.Value(documentRequestKey{}).(*documentRequest)
	if req == nil || challenge.Method != "docs.save" || req.state.Stage != "sent" {
		return challenge
	}

	req.state.Stage = "captcha"
	req.state.SID, req.state.Image = challenge.SID, challenge.Image
	req.state.RedirectURI, req.state.Subcode = challenge.RedirectURI, challenge.Subcode
	req.state.RemixID, req.state.ContentType = req.remixID, req.contentType
	req.state.ChallengeUntil = req.sentAt.Add(5 * time.Minute)
	if req.priorSession != "" && req.priorSession == captchaSession(challenge.RedirectURI) {
		req.state.ChallengeUntil = req.proofUntil
		if req.refresh {
			req.state.ChallengeUntil = req.priorUntil
		}
	}

	return errors.Join(challenge, req.store(context.WithoutCancel(ctx), *req.state))
}

type documentResumeMode uint8

const (
	documentResumeClassic documentResumeMode = iota
	documentResumeBrowser
	documentRefreshChallenge
)

func (c *Client) RefreshDocumentChallenge(ctx context.Context, groupID int64, state DocumentSaveState,
	store func(context.Context, DocumentSaveState) error) (string, error) {
	return c.resumeDocumentSave(ctx, groupID, state, "", documentRefreshChallenge, store)
}

func (c *Client) ResumeDocumentSave(ctx context.Context, groupID int64, state DocumentSaveState, answer string,
	store func(context.Context, DocumentSaveState) error) (string, error) {
	return c.resumeDocumentSave(ctx, groupID, state, answer, documentResumeClassic, store)
}

func (c *Client) ResumeBrowserDocumentSave(ctx context.Context, groupID int64, state DocumentSaveState, proof string,
	store func(context.Context, DocumentSaveState) error) (string, error) {
	return c.resumeDocumentSave(ctx, groupID, state, proof, documentResumeBrowser, store)
}

func (c *Client) resumeDocumentSave(ctx context.Context, groupID int64, state DocumentSaveState, answer string, mode documentResumeMode,
	store func(context.Context, DocumentSaveState) error) (string, error) {
	if mode == documentRefreshChallenge && (state.Stage != "captcha" || state.RefreshUsed ||
		state.File == "" || state.Size <= 0 || state.Hash == "") {
		return "", ErrDocumentSaveUnresolved
	}

	if state.Stage != "captcha" && state.Stage != "receipt" {
		return "", ErrDocumentSaveUnresolved
	}

	token, err := c.tokens.AccessToken(ctx)
	if err != nil || state.TokenHash == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != state.TokenHash {
		return "", errors.New("VK credential changed or is unavailable")
	}

	request := &documentRequest{state: &state, store: store, refresh: mode == documentRefreshChallenge}
	ctx = context.WithValue(ctx, documentRequestKey{}, request)

	if state.Stage == "captcha" {
		if state.ID != 0 || state.Owner != 0 {
			return "", ErrDocumentSaveUnresolved
		}
		if state.File == "" || (mode != documentRefreshChallenge && strings.TrimSpace(answer) == "") {
			return "", errors.New("document CAPTCHA is incomplete")
		}

		params := api.Params{"file": state.File, "title": state.Title}
		switch mode {
		case documentResumeBrowser:
			if _, err := state.BrowserChallenge(); err != nil {
				return "", err
			}

			request.proofUntil = state.ChallengeUntil
			params["success_token"], params["remixstlid"] = answer, state.RemixID
		case documentResumeClassic:
			if state.RedirectURI != "" || !hasImageCaptcha(state) {
				return "", errors.New("document CAPTCHA requires a supported browser challenge")
			}

			params = params.CaptchaSID(state.SID).CaptchaKey(answer)
		}
		docs, err := c.api.DocsSave(params.WithContext(ctx))
		if err != nil {
			return "", err
		}

		if err := checkpointDocumentReceipt(ctx, request, docs.Doc.OwnerID, docs.Doc.ID); err != nil {
			return "", err
		}
	}

	if state.Stage != "receipt" || state.ID <= 0 || state.Owner == 0 || state.Size <= 0 || state.Hash == "" {
		return "", errors.New("document result is unresolved; reconcile before another upload")
	}

	if int64(state.Owner) != -groupID {
		users, err := c.api.UsersGet(api.Params{}.WithContext(ctx))
		if err != nil || len(users) != 1 || users[0].ID != state.Owner {
			return "", errors.New("VK document owner could not be verified")
		}
	}
	return c.verifyDocumentBytes(ctx, state, false)
}

// VerifyExistingGIF проверяет готовый документ, не выполняя сохранение или публикацию.
func (c *Client) VerifyExistingGIF(ctx context.Context, state DocumentSaveState) (string, error) {
	return c.verifyDocumentBytes(ctx, state, true)
}

func (c *Client) verifyDocumentBytes(ctx context.Context, state DocumentSaveState, gif bool) (string, error) {
	ref := fmt.Sprintf("%d_%d", state.Owner, state.ID)
	docs, err := c.api.DocsGetByID(api.Params{"docs": ref}.WithContext(ctx))
	if err != nil || len(docs) != 1 || docs[0].ID != state.ID || docs[0].OwnerID != state.Owner ||
		docs[0].Title != state.Title || docs[0].Size != state.Size || !safeVKChallenge(docs[0].URL) {
		return "", errors.New("VK document metadata could not be verified")
	}

	if gif && (!strings.EqualFold(docs[0].Ext, "gif") || docs[0].Type != 3 ||
		(docs[0].AccessKey != "" && !documentAccessKey.MatchString(docs[0].AccessKey))) {
		return "", errors.New("VK did not confirm a valid GIF document")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, docs[0].URL, nil)
	if err != nil {
		return "", errors.New("invalid VK document URL")
	}

	client := *c.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !safeVKChallenge(req.URL.String()) {
			return http.ErrUseLastResponse
		}

		return nil
	}
	response, err := client.Do(req)
	if err != nil {
		return "", uploadTransportError(err)
	}
	defer response.Body.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(response.Body, int64(state.Size)+1))
	if err != nil || response.StatusCode != http.StatusOK || n != int64(state.Size) || fmt.Sprintf("%x", hash.Sum(nil)) != state.Hash {
		return "", errors.New("VK document bytes do not match uploaded bytes")
	}

	if gif && docs[0].AccessKey != "" {
		ref += "_" + docs[0].AccessKey
	}

	return "doc" + ref, nil
}

func checkpointDocumentReceipt(ctx context.Context, req *documentRequest, owner, id int) error {
	if id <= 0 || owner == 0 {
		return errors.New("invalid VK document receipt")
	}

	req.state.Stage, req.state.Owner, req.state.ID = "receipt", owner, id

	return req.store(context.WithoutCancel(ctx), *req.state)
}

func safeVKChallenge(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}

	host := u.Hostname()

	return host == "vk.com" || host == "vk.ru" || strings.HasSuffix(host, ".vk.com") ||
		strings.HasSuffix(host, ".vk.ru") || strings.HasSuffix(host, ".userapi.com") || strings.HasSuffix(host, ".vkuserphoto.ru")
}

func hasImageCaptcha(state DocumentSaveState) bool {
	if state.SID == "" || !safeVKChallenge(state.Image) {
		return false
	}

	u, _ := url.Parse(state.Image)

	return !isCaptchaPlaceholder(u)
}

func isCaptchaPlaceholder(u *url.URL) bool {
	return strings.EqualFold(path.Base(u.Path), "image_not_supported.png")
}

func DocumentCaptchaLink(state DocumentSaveState) (string, error) {
	if state.Stage == "captcha" && state.ID == 0 && state.Owner == 0 {
		if state.RedirectURI == "" {
			if hasImageCaptcha(state) {
				return state.Image, nil
			}
		} else if safeVKChallenge(state.RedirectURI) {
			u, _ := url.Parse(state.RedirectURI)
			host := u.Hostname()
			if !isCaptchaPlaceholder(u) && (host == "vk.com" || host == "vk.ru" ||
				strings.HasSuffix(host, ".vk.com") || strings.HasSuffix(host, ".vk.ru")) {
				return state.RedirectURI, nil
			}
		}
	}

	return "", errors.New("no supported CAPTCHA link to display")
}

// DocumentBrowserChallenge содержит только данные, необходимые виджету VK.
type DocumentBrowserChallenge struct {
	Method, Image                     string
	RedirectURI, RemixID, ContentType string
	Subcode                           api.ErrorSubtype
	Until                             time.Time
}

func (DocumentBrowserChallenge) String() string {
	return "VK browser challenge (private details omitted)"
}
func (DocumentBrowserChallenge) GoString() string {
	return "VK browser challenge (private details omitted)"
}

func (state DocumentSaveState) BrowserChallenge() (DocumentBrowserChallenge, error) {
	link, err := DocumentCaptchaLink(state)
	if err != nil || state.RedirectURI == "" || link != state.RedirectURI || !validCaptchaRemixID(state.RemixID) ||
		state.ContentType != "application/json" || captchaSession(link) == "" {
		return DocumentBrowserChallenge{}, errors.New("no supported VK browser CAPTCHA in saved operation")
	}
	if !time.Now().Before(state.ChallengeUntil) {
		return DocumentBrowserChallenge{}, errors.New("VK browser CAPTCHA has expired")
	}

	return DocumentBrowserChallenge{RedirectURI: link, RemixID: state.RemixID, ContentType: state.ContentType,
		Subcode: state.Subcode, Until: state.ChallengeUntil}, nil
}

func captchaSession(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	return u.Query().Get("session_token")
}
