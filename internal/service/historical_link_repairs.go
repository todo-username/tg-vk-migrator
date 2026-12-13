package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

const (
	historicalBatchSize    = 32
	historicalBatchBudget  = 60 * time.Second
	historicalEditInterval = 15 * time.Second
)

type historicalLinkGate struct {
	nextEdit time.Time
	mu       sync.Mutex
	idle     map[int64]bool
	cancel   context.CancelFunc
}

func (g *historicalLinkGate) setIdle(channelID int64, idle bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.idle == nil {
		g.idle = make(map[int64]bool)
	}

	g.idle[channelID] = idle
	if !idle && g.cancel != nil {
		g.cancel()
	}
}

func (g *historicalLinkGate) start(ctx context.Context, mappings map[int64]int64) (context.Context, func()) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.cancel != nil || len(mappings) == 0 {
		return nil, nil
	}

	for channelID := range mappings {
		if !g.idle[channelID] {
			return nil, nil
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	g.cancel = cancel

	return runCtx, func() {
		cancel()
		g.mu.Lock()
		g.cancel = nil
		g.mu.Unlock()
	}
}

type historicalLinkVK interface {
	linkRepairVK
	ReadPublishedLinkText(ctx context.Context, groupID, postID, commentID int64) (string, error)
}

var errHistoricalTargetMissing = errors.New("historical link target has not been published")

type historicalLinkAttempt struct {
	journal    *historicalJournal
	recovering bool
	hold       bool
	candidate  *repository.HistoricalLinkCandidate
	stage      string
	state      string
	err        error
}

// Воркер выводит возвращённую ошибку целиком. Сохраняем цепочку для errors.Is/As без вывода параметров запроса.
type historicalLinkError struct{ cause error }

func (e historicalLinkError) Error() string { return "historical link repair failed" }
func (e historicalLinkError) Unwrap() error { return e.cause }

func (s *MigrationService) logHistoricalLinkAttempt(mapping domain.ChannelMapping, attempt historicalLinkAttempt, runErr, saveErr error) {
	fields := []any{"vk_group_id", mapping.VKGroupID, "stage", attempt.stage}
	if c := attempt.candidate; c != nil {
		fields = append(fields, "version", c.Version, "vk_post_id", c.PostID, "vk_comment_id", c.CommentID)
	}

	if runErr != nil || saveErr != nil {
		fields = append(fields, "computed_state", attempt.state)
		attempt.state = "unsaved"
	}

	fields = append(fields, "state", attempt.state)

	var responseCode api.ErrorType
	if errors.As(attempt.err, &responseCode) {
		fields = append(fields, "vk_error_code", int(responseCode))
	}

	var captcha *vk.CaptchaError
	reason := ""
	switch {
	case errors.As(attempt.err, &captcha):
		reason = "captcha"
		switch captcha.Method {
		case "wall.getById", "wall.getComment", "wall.edit", "wall.editComment", "docs.save":
			fields = append(fields, "vk_method", captcha.Method)
		}
	case errors.Is(attempt.err, errHistoricalJournal):
		reason = "historical_journal_failed"
	case errors.Is(attempt.err, vk.ErrHistoricalCommentEditUnavailable):
		reason = "editability_unconfirmed"
	case errors.Is(attempt.err, vk.ErrLinkRepairStateConflict):
		reason = "state_mismatch"
	case errors.Is(attempt.err, vk.ErrLinkRepairTextConflict):
		reason = "text_mismatch"
	case errors.Is(attempt.err, errHistoricalTargetMissing):
		reason = "target_unpublished"
	case errors.Is(attempt.err, vk.ErrLinkRepairConflict):
		reason = "conflict"
	case attempt.stage == "idle" && attempt.err == nil:
		reason = "queue_busy"
	case attempt.err != nil:
		switch attempt.stage {
		case "lock":
			reason = "lock_failed"
		case "vk_read", "vk_target", "vk_preview", "vk_apply":
			reason = "vk_error"
		default:
			reason = attempt.stage + "_failed"
		}
	}

	if saveErr != nil {
		fields = append(fields, "save_result", "failed")
		if reason == "" {
			reason = "save_failed"
		}
	}

	err := errors.Join(runErr, attempt.err, saveErr)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	}

	if reason != "" {
		s.log.Warn("Historical link repair", append(fields, "reason", reason)...)

		return
	}

	s.log.Info("Historical link repair", fields...)
}

// runHistoricalBatch ограничивает проход, не прерывая текущую операцию по общему бюджету.
func runHistoricalBatch(ctx context.Context, step func() (bool, error)) error {
	deadline := time.Now().Add(historicalBatchBudget)
	for i := 0; i < historicalBatchSize; i++ {
		if i > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		if !time.Now().Before(deadline) {
			return nil
		}

		progressed, err := step()
		if err != nil || !progressed {
			return err
		}
	}

	return nil
}

func (g *historicalLinkGate) waitEdit(ctx context.Context) error {
	g.mu.Lock()
	nextEdit := g.nextEdit
	g.mu.Unlock()

	delay := time.Until(nextEdit)
	if delay <= 0 {
		return ctx.Err()
	}

	if deadline, ok := ctx.Deadline(); ok && !nextEdit.Before(deadline) {
		return context.DeadlineExceeded
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (g *historicalLinkGate) finishEdit() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextEdit = time.Now().Add(historicalEditInterval)
}

func (s *MigrationService) repairHistoricalLinks(ctx context.Context, mapping domain.ChannelMapping) error {
	first := true

	return runHistoricalBatch(ctx, func() (bool, error) {
		if !first {
			blocked, err := s.postRepo.HasPendingDocumentSave(ctx, mapping.TelegramChannelID, mapping.VKGroupID)
			if err != nil || blocked {
				return false, err
			}

			edits, err := s.postRepo.PendingLinkEdits(ctx, mapping)
			if err != nil || len(edits) > 0 {
				return false, err
			}
		}

		first = false
		var progressed bool
		err := s.repairHistoricalLinkCandidate(ctx, mapping, &progressed)

		return progressed, err
	})
}

func (s *MigrationService) repairHistoricalLinkCandidate(ctx context.Context, mapping domain.ChannelMapping, progressed *bool) (result error) {
	runCtx, done := s.historicalLinks.start(ctx, s.cfg.ChannelMappings)
	if done == nil {
		return nil
	}
	defer done()

	attempt := historicalLinkAttempt{stage: "idle", state: "skipped"}
	var runErr, saveErr error
	defer func() {
		if result != nil {
			result = historicalLinkError{result}
		}

		if attempt.candidate != nil || result != nil || attempt.stage == "idle" {
			s.logHistoricalLinkAttempt(mapping, attempt, runErr, saveErr)
		}
	}()

	idle, err := s.historicalLinksIdle(runCtx)
	if err != nil || !idle {
		attempt.err = err

		return err
	}

	attempt.stage = "historical_journal"
	attempt.journal, err = s.documentJournal.lockHistorical()
	if errors.Is(err, errHistoricalBusy) {
		return nil
	}

	if err != nil {
		attempt.err = err

		return err
	}
	defer attempt.journal.dir.Close()

	entry, err := attempt.journal.read()
	if err != nil || entry != nil {
		attempt.err = err

		return err
	}

	attempt.stage = "start_sweep"
	if err := s.postRepo.StartHistoricalLinkSweep(runCtx, mapping); err != nil {
		attempt.err = err

		return err
	}

	attempt.stage = "select"
	candidate, err := s.postRepo.NextHistoricalLinkCandidate(runCtx, mapping, s.cfg.VKRepairHistoricalLinksDryRun)
	if err != nil || candidate == nil {
		attempt.err = err

		return err
	}

	attempt.candidate = candidate
	attempt.stage = "client"
	client, ok := s.vkClient.(historicalLinkVK)
	if !ok {
		attempt.err = errors.New("VK client does not support historical link repair")

		return attempt.err
	}

	attempt.state, attempt.err = s.processHistoricalLinkCandidate(runCtx, mapping, client, &attempt)
	runErr = runCtx.Err()
	if runErr != nil {
		return nil
	}

	if attempt.state == "done" || attempt.state == "unchanged" {
		candidate.Plan = nil
	}

	saveErr = s.postRepo.SaveHistoricalLinkRepair(runCtx, mapping, candidate, attempt.state)

	// Недоступная правка не прерывает пакет, если план сохранён, а отправки не было.
	if saveErr == nil && runCtx.Err() == nil && attempt.state == "waiting" &&
		attempt.stage == "vk_apply" && candidate.CommentID > 0 &&
		attempt.err == vk.ErrHistoricalCommentEditUnavailable {
		active, journalErr := attempt.journal.read()
		if journalErr != nil || active != nil {
			attempt.stage = "historical_journal"
			attempt.err = errors.Join(attempt.err, errHistoricalJournal, journalErr)

			return attempt.err
		}

		*progressed = true

		return nil
	}

	*progressed = attempt.err == nil && saveErr == nil &&
		(attempt.state == "done" || attempt.state == "unchanged" || attempt.state == "previewed")

	return errors.Join(attempt.err, saveErr)
}

func (s *MigrationService) historicalLinksIdle(ctx context.Context) (bool, error) {
	for channelID, groupID := range s.cfg.ChannelMappings {
		post, err := s.postRepo.GetNextPost(ctx, channelID, groupID)
		if err != nil || post != nil {
			return false, err
		}
	}

	return ctx.Err() == nil, ctx.Err()
}

func (s *MigrationService) processHistoricalLinkCandidate(ctx context.Context, mapping domain.ChannelMapping, client historicalLinkVK,
	attempt *historicalLinkAttempt) (string, error) {
	candidate := attempt.candidate
	dryRun := s.cfg.VKRepairHistoricalLinksDryRun
	var plan linkRepairPlan
	if len(candidate.Plan) > 0 {
		attempt.stage = "decode_plan"
		if err := json.Unmarshal(candidate.Plan, &plan); err != nil {
			return "conflict", fmt.Errorf("invalid stored historical link repair plan: %w", err)
		}
	} else {
		var err error
		plan, err = s.planHistoricalLinkRepair(ctx, mapping, client, attempt)
		if err != nil {
			return "waiting", err
		}

		if plan.Previous == plan.Desired {
			if dryRun {
				return "previewed", nil
			}

			return "unchanged", nil
		}

		state, _, err := attempt.repairLinkPlan(ctx, s.postRepo, s.commentRepo, client, mapping, candidate.PostID, candidate.CommentID, plan, false)
		if errors.Is(err, vk.ErrLinkRepairConflict) {
			return "conflict", err
		}

		if err != nil {
			return "waiting", err
		}

		if dryRun {
			s.logHistoricalLinkPreview(mapping, candidate, plan)

			return "previewed", nil
		}

		attempt.stage = "encode_plan"
		plan.State = state
		candidate.Plan, err = json.Marshal(plan)
		if err != nil {
			return "waiting", err
		}

		// После потери ответа следующая попытка сверяет ту же пару текстов и состояние вложений.
		attempt.stage = "save_plan"
		if err := s.postRepo.SaveHistoricalLinkRepair(ctx, mapping, candidate, "waiting"); err != nil {
			return "waiting", err
		}
	}

	attempt.stage = "idle"
	idle, err := s.historicalLinksIdle(ctx)
	if err != nil || !idle {
		return "waiting", err
	}

	var entry *historicalEdit
	if !dryRun {
		ctx, entry = attempt.beginHistoricalEdit(ctx, mapping)
		ctx = vk.WithHistoricalCommentEditability(ctx)
		ctx = vk.WithHistoricalEditPacing(ctx, s.historicalLinks.waitEdit, s.historicalLinks.finishEdit)
	}

	_, _, err = attempt.repairLinkPlan(ctx, s.postRepo, s.commentRepo, client, mapping, candidate.PostID, candidate.CommentID, plan, !dryRun)
	if errors.Is(err, vk.ErrLinkRepairConflict) {
		return "conflict", err
	}

	// Подтверждённый отказ VK сохраняет обычный cooldown. При потере ответа требуется сверка.
	if entry != nil && entry.Edit.Stage == "sent" && (err == nil || vk.PublicationRejected(err)) {
		if clearErr := attempt.journal.clear(); clearErr != nil {
			attempt.stage = "historical_journal"

			return "waiting", errors.Join(err, clearErr)
		}
	}

	if err != nil {
		return "waiting", err
	}

	if dryRun {
		s.logHistoricalLinkPreview(mapping, candidate, plan)

		return "previewed", nil
	}

	return "done", nil
}

func (s *MigrationService) logHistoricalLinkPreview(mapping domain.ChannelMapping, candidate *repository.HistoricalLinkCandidate, plan linkRepairPlan) {
	s.log.Info("Historical link repair dry-run", "vk_group_id", mapping.VKGroupID, "vk_post_id", candidate.PostID,
		"vk_comment_id", candidate.CommentID, "targets", plan.Targets, "header_changed", plan.HeaderChanged)
}

func (s *MigrationService) planHistoricalLinkRepair(ctx context.Context, mapping domain.ChannelMapping, client historicalLinkVK,
	attempt *historicalLinkAttempt) (linkRepairPlan, error) {
	candidate := attempt.candidate
	attempt.stage = "plan"

	// Сначала проверяем принадлежность записи и отсутствие другой отложенной правки.
	if _, _, err := s.postRepo.LinkRepairRecord(ctx, mapping, candidate.PostID, candidate.CommentID); err != nil {
		return linkRepairPlan{}, err
	}

	var replyTargets []domain.TelegramMessageRef
	if err := json.Unmarshal(candidate.ReplyTargets, &replyTargets); err != nil {
		return linkRepairPlan{}, err
	}

	originalURLs := make(map[string]bool)
	_, _, _ = replaceTelegramLinks(candidate.Text, false, func(raw string) (string, bool, error) {
		_, _, internal, replacement := s.describeTelegramLink(mapping, raw, 0)
		if (internal || replacement != "") && (!candidate.ExternalOnly || strings.HasPrefix(replacement, "@")) {
			originalURLs[raw] = true
		}

		return "", false, nil
	})

	if len(originalURLs) == 0 && (candidate.ExternalOnly || len(replyTargets) == 0) &&
		candidate.ReplyContext == "" && candidate.Header == "" {
		return linkRepairPlan{}, nil
	}

	attempt.stage = "vk_read"
	previous, err := client.ReadPublishedLinkText(ctx, mapping.VKGroupID, candidate.PostID, candidate.CommentID)
	if err != nil {
		return linkRepairPlan{}, err
	}

	attempt.stage = "resolve_links"
	var targets []linkRepairTarget
	seenTargets := make(map[linkRepairTarget]bool)
	lines := strings.Split(previous, "\n")
	headerChanged := false
	if candidate.Header != "" {
		original := strings.Split(candidate.Text, "\n")
		// Предыдущие проходы могли исправить старую подпись целиком или частично.
		headers := []string{candidate.Header, repairCommentHeader(candidate.Header, false), withoutLegacyTelegramHeader(candidate.Header)}
		for _, header := range headers {
			headers = append(headers, withoutCommentMentions(header, false))
		}
		for _, header := range headers {
			if repeatedLeadingHeader(lines, header) > repeatedLeadingHeader(original, header) {
				lines[0] = withoutCommentHeaderMentions(withoutLegacyTelegramHeader(header))
				headerChanged = lines[0] != header

				break
			}
		}
	}

	replyLines := strings.Split(candidate.ReplyContext, "\n")
	for i, line := range lines {
		rendered, _, err := replaceTelegramLinks(line, false, func(raw string) (string, bool, error) {
			fromReply := line != "" && slices.Contains(replyLines, line)
			var channelID int64
			if fromReply && strings.HasPrefix(line, "Ответ на элемент №") &&
				strings.HasSuffix(line, " альбома публикации: "+raw) {
				// Сохранённая подпись альбома указывает на исходный канал, даже если его username сменился.
				channelID = telegram.RawChannelID(mapping.TelegramChannelID)
			}
			ref, target, internal, replacement := s.describeTelegramLink(mapping, raw, channelID)
			if candidate.ExternalOnly && !strings.HasPrefix(replacement, "@") || channelID > 0 && target != mapping {
				return "", false, nil
			}
			if channelID == 0 && !historicalLinkInSource(line, raw, originalURLs, target, ref, replyTargets) &&
				!fromReply {
				return "", false, nil
			}
			if replacement != "" || !internal {
				return replacement, false, nil
			}

			id, err := s.postRepo.FindPublishedVKPost(ctx, target, ref.messageID)
			if err != nil {
				return "", false, err
			}
			if id == 0 {
				return "", false, errHistoricalTargetMissing
			}

			key := linkRepairTarget{GroupID: target.VKGroupID, PostID: id}
			if !seenTargets[key] {
				targets = append(targets, key)
				seenTargets[key] = true
			}

			return fmt.Sprintf("https://vk.ru/wall-%d_%d", target.VKGroupID, id), false, nil
		})
		if err != nil {
			return linkRepairPlan{}, err
		}
		lines[i] = rendered
	}

	return linkRepairPlan{Previous: previous, Desired: strings.Join(lines, "\n"), Targets: targets, HeaderChanged: headerChanged}, nil
}

// repeatedLeadingHeader защищает дословную цитату подписи в начале пользовательского текста.
func repeatedLeadingHeader(lines []string, header string) int {
	header = normalizeHistoricalHeader(header)
	for i, line := range lines {
		if normalizeHistoricalHeader(line) != header {
			return i
		}
	}

	return len(lines)
}

var historicalVKHeaderMention = regexp.MustCompile(` \(\[(id|club|public)[0-9]+\|(@[A-Za-z0-9_]+)\]\)$`)

// normalizeHistoricalHeader учитывает разметку упоминаний VK только при сравнении подписей.
func normalizeHistoricalHeader(header string) string {
	if strings.ContainsAny(header, "\r\n") || strings.Count(header, " → ") > 1 {
		return header
	}

	author, target, reply := strings.Cut(header, " → ")
	author = historicalVKHeaderMention.ReplaceAllString(author, " (${2})")
	if reply {
		return author + " → " + historicalVKHeaderMention.ReplaceAllString(target, " (${2})")
	}

	return author
}

func historicalLinkInSource(line, url string, originals map[string]bool,
	target domain.ChannelMapping, ref telegramPostLink, replies []domain.TelegramMessageRef) bool {
	if originals[url] {
		return true
	}

	if line != "Ответ на публикацию: "+url {
		return false
	}

	for _, reply := range replies {
		if reply.ChannelID == telegram.RawChannelID(target.TelegramChannelID) && reply.MessageID == ref.messageID {
			return true
		}
	}

	return false
}
