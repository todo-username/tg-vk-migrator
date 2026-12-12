package vkid

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// VerifyUser проверяет субъект действующего токена через VK ID для указанного приложения.
func VerifyUser(ctx context.Context, client *http.Client, token *Token) error {
	query := url.Values{"client_id": {token.ClientID}}
	form := url.Values{"access_token": {token.AccessToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://id.vk.com/oauth2/user_info?"+query.Encode(), strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("could not prepare VK ID user verification")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	safeClient := *client
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reply, err := safeClient.Do(req)
	if err != nil {
		return errors.New("VK ID user verification request failed")
	}
	defer reply.Body.Close()

	var result struct {
		User struct {
			ID json.RawMessage `json:"user_id"`
		} `json:"user"`
		Error json.RawMessage `json:"error"`
	}
	if reply.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(reply.Body, 1<<20)).Decode(&result) != nil ||
		len(result.Error) != 0 || token.UserID <= 0 {
		return errors.New("VK ID did not verify the active account and application")
	}
	id := strconv.FormatInt(token.UserID, 10)
	if string(result.User.ID) != id && string(result.User.ID) != strconv.Quote(id) {
		return errors.New("VK ID returned a different account")
	}

	return nil
}
