package vk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

// NewPollProbeClient uses the production request builders and skips rate-limit
// retries and redirects. A definitive authorization refusal can refresh the token.
func NewPollProbeClient(tokens TokenProvider, limiter *ratelimiter.RateLimiter, log logger.Logger) *Client {
	client := NewClient(tokens, limiter, log)
	client.pollProbe = true
	client.api.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// InspectWallPoll reads the existing poll using the same API as migration.
func (c *Client) InspectWallPoll(ctx context.Context, groupID, pollID int64) error {
	_, err := c.readWallPoll(ctx, groupID, pollID)
	return err
}

type pollRequestError struct {
	cause         error
	detail        string
	accessFailure bool
}

func (e *pollRequestError) Error() string { return fmt.Sprintf("%v (%s)", e.cause, e.detail) }
func (e *pollRequestError) Unwrap() error { return e.cause }

func hasPollAttachment(parameters []api.Params) bool {
	for _, p := range parameters {
		for attachment := range strings.SplitSeq(api.FmtValue(p["attachments"], 0), ",") {
			if strings.HasPrefix(attachment, "poll") {
				return true
			}
		}
	}
	return false
}

// Only fixed vocabulary is emitted. Values, IDs, quoted data, URLs, and
// unfamiliar fragments of error_msg can contain credentials or user content.
var (
	pollErrorContractions = strings.NewReplacer("can't", "cannot", "can’t", "cannot")
	pollErrorWords        = regexp.MustCompile(`[\pL\pN_-]+`)
	pollErrorValues       = regexp.MustCompile(`(?i)(?:\b(?:access_token|refresh_token|access_key|client_secret|authorization|guid)\b["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)|\b(?:message|question|add_answers)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)|[a-z][a-z0-9+.-]*://[^\s]+|\bbearer\s+[^\s,;]+)`)
	pollErrorVocabulary   = strings.Fields(
		"a access add_answers administrator already an anonymous another application are attach attached attachment attachments author available be been belong belongs " +
			"board by can cannot closed community content denied different disabled does empty error exist existing expired forbidden for from_group group " +
			"has in incorrect insufficient invalid is limited media message missing moderation must no not object of on one only or " +
			"owner owner_id parameter parameters permission poll poll_id polls post private publish published reason required restricted " +
			"scope specified supported text the this to token too type unavailable unsupported user valid wall was with without wrong " +
			"анонимный без владелец вложение вложения доступ запрещено закрыт закрытый может недействительный " +
			"недоступен нельзя не найден неверный невозможно опрос опроса отсутствует параметры права " +
			"прикрепить публикации пустой сообщества стене текст текста только требуется")
	pollErrorAccess = regexp.MustCompile(`\b(?:access denied|permission denied|insufficient permissions?|insufficient scope|forbidden|private poll|restricted access)\b|доступ запрещ[её]н|недостаточно прав`)
)

func pollAPIError(method string, response *api.Error, cause error, token string) error {
	message := response.Message
	if token != "" {
		message = strings.ReplaceAll(message, token, " [REDACTED] ")
	}
	message = strings.ToLower(pollErrorValues.ReplaceAllString(message, " [REDACTED] "))
	message = pollErrorContractions.Replace(message)
	words := pollErrorWords.FindAllString(message, 65)
	var safe []string
	for _, word := range words {
		if !slices.Contains(pollErrorVocabulary, word) {
			word = "[omitted]"
			if len(safe) > 0 && safe[len(safe)-1] == word {
				continue
			}
		}
		safe = append(safe, word)
	}
	detail := fmt.Sprintf("%s code=%d subcode=%d error_msg=%q", method, response.Code, response.Subcode, strings.Join(safe, " "))
	return &pollRequestError{cause: cause, detail: detail, accessFailure: pollErrorAccess.MatchString(message)}
}

// PollProbeFailure distinguishes explicit refusals from outcomes which cannot
// be inferred from transport errors, timeouts, or malformed responses.
func PollProbeFailure(err error, write bool) string {
	var response *pollRequestError
	hasResponse := errors.As(err, &response)
	message := "VK did not provide a usable response"
	if hasResponse {
		message = response.detail
	}
	var category string
	switch {
	case errors.Is(err, errPublicationNotSent):
		category = "not_sent"
	case errors.Is(err, api.ErrAuth), errors.Is(err, api.ErrAccess), errors.Is(err, api.ErrPermission),
		errors.Is(err, api.ErrPollsAccess), errors.Is(err, api.ErrAccessGroup), errors.Is(err, api.ErrWallAccessPost),
		errors.Is(err, api.ErrMethodPermission), errors.Is(err, api.ErrWallAddPost), hasResponse && response.accessFailure:
		category = "access_denied"
	case PublicationRejected(err), errors.Is(err, api.ErrPollsPollID), errors.Is(err, api.ErrPollsAnswerID):
		category = "rejected"
	case write:
		category = "unknown_result"
	default:
		category = "read_failed"
	}
	return category + ": " + message
}
