package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type historicalLinkGate struct {
	mu     sync.Mutex
	idle   map[int64]bool
	cancel context.CancelFunc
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

func (s *MigrationService) repairHistoricalLinks(ctx context.Context, mapping domain.ChannelMapping) error {
	runCtx, done := s.historicalLinks.start(ctx, s.cfg.ChannelMappings)
	if done == nil {
		return nil
	}
	defer done()

	idle, err := s.historicalLinksIdle(runCtx)
	if err != nil || !idle {
		return err
	}

	if err := s.postRepo.StartHistoricalLinkSweep(runCtx, mapping); err != nil {
		return err
	}

	candidate, err := s.postRepo.NextHistoricalLinkCandidate(runCtx, mapping, s.cfg.VKRepairHistoricalLinksDryRun)
	if err != nil || candidate == nil {
		return err
	}

	client, ok := s.vkClient.(historicalLinkVK)
	if !ok {
		return errors.New("VK client does not support historical link repair")
	}

	state, err := s.processHistoricalLinkCandidate(runCtx, mapping, client, candidate)
	if runCtx.Err() != nil {
		return nil
	}

	if state == "done" || state == "unchanged" {
		candidate.Plan = nil
	}

	saveErr := s.postRepo.SaveHistoricalLinkRepair(runCtx, mapping, candidate, state)

	return errors.Join(err, saveErr)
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
	candidate *repository.HistoricalLinkCandidate) (string, error) {
	dryRun := s.cfg.VKRepairHistoricalLinksDryRun
	var plan linkRepairPlan
	if len(candidate.Plan) > 0 {
		if err := json.Unmarshal(candidate.Plan, &plan); err != nil {
			return "conflict", fmt.Errorf("invalid stored historical link repair plan: %w", err)
		}
	} else {
		var err error
		plan, err = s.planHistoricalLinkRepair(ctx, mapping, client, candidate)
		if err != nil {
			return "waiting", err
		}

		if plan.Previous == plan.Desired {
			if dryRun {
				return "previewed", nil
			}

			return "unchanged", nil
		}

		state, _, err := repairLinkPlan(ctx, s.postRepo, s.commentRepo, client, mapping, candidate.PostID, candidate.CommentID, plan, false)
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

		plan.State = state
		candidate.Plan, err = json.Marshal(plan)
		if err != nil {
			return "waiting", err
		}

		// После потери ответа следующая попытка сверяет ту же пару текстов и состояние вложений.
		if err := s.postRepo.SaveHistoricalLinkRepair(ctx, mapping, candidate, "waiting"); err != nil {
			return "waiting", err
		}
	}

	idle, err := s.historicalLinksIdle(ctx)
	if err != nil || !idle {
		return "waiting", err
	}

	_, _, err = repairLinkPlan(ctx, s.postRepo, s.commentRepo, client, mapping, candidate.PostID, candidate.CommentID, plan, !dryRun)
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

	return "done", nil
}

func (s *MigrationService) logHistoricalLinkPreview(mapping domain.ChannelMapping, candidate *repository.HistoricalLinkCandidate, plan linkRepairPlan) {
	s.log.Info("Historical link repair dry-run", "vk_group_id", mapping.VKGroupID, "vk_post_id", candidate.PostID,
		"vk_comment_id", candidate.CommentID, "targets", plan.Targets, "header_changed", plan.HeaderChanged)
}

func (s *MigrationService) planHistoricalLinkRepair(ctx context.Context, mapping domain.ChannelMapping, client historicalLinkVK,
	candidate *repository.HistoricalLinkCandidate) (linkRepairPlan, error) {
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

	previous, err := client.ReadPublishedLinkText(ctx, mapping.VKGroupID, candidate.PostID, candidate.CommentID)
	if err != nil {
		return linkRepairPlan{}, err
	}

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
				return "", false, errors.New("historical link target has not been published")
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
	for i, line := range lines {
		if line != header {
			return i
		}
	}

	return len(lines)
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
