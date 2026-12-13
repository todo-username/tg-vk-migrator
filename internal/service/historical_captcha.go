package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func historicalMethod(comment int64) string {
	if comment > 0 {
		return "wall.editComment"
	}

	return "wall.edit"
}

func (j *historicalJournal) checkpoint(ctx context.Context, entry *historicalEdit, proof string) context.Context {
	return vk.WithWallEditCheckpoint(ctx, entry.Edit, proof, func(state vk.WallEditState) error {
		entry.Edit = state

		return j.save(*entry)
	})
}

func (entry *historicalEdit) status() string {
	stage, next := entry.Edit.Stage, "check"
	switch stage {
	case "captcha":
		if !time.Now().Before(entry.Edit.Challenge.Until) {
			stage, next = "expired", "retry"
		} else {
			next = "resume-web"
		}
	case "sent":
		next = "check"
	case "unsupported":
		next = "check (unsupported CAPTCHA, editing blocked)"
	}

	return fmt.Sprintf("operation=%s channel=%d group=%d version=%d vk_post_id=%d vk_comment_id=%d method=%s stage=%s next=%s",
		entry.Operation, entry.Pair.TelegramChannelID, entry.Pair.VKGroupID, entry.Version, entry.Post, entry.Comment, entry.Edit.Method, stage, next)
}

func ManageHistoricalCaptcha(ctx context.Context, cfg *config.Config, posts *repository.PostRepository, comments *repository.CommentRepository,
	client *vk.Client, key *DocumentJournal, action, operation string, complete CompleteBrowserCaptcha) (string, error) {
	journal, err := key.lockHistorical()
	if err != nil {
		return "", err
	}
	defer journal.dir.Close()

	entry, err := journal.read()
	if err != nil {
		return "", err
	}

	if entry == nil {
		if action != "status" {
			return "", errors.New("no blocked historical VK edit")
		}

		return "no blocked historical VK edit", nil
	}

	if action == "status" {
		return entry.status(), nil
	}

	pair := entry.Pair
	if !cfg.VKRepairHistoricalLinks || cfg.VKRepairHistoricalLinksDryRun || operation != entry.Operation ||
		pair.VKGroupID <= 0 || cfg.ChannelMappings[pair.TelegramChannelID] != pair.VKGroupID ||
		entry.Edit.Method != historicalMethod(entry.Comment) || client == nil {
		return "", errors.New("historical VK recovery requires true mode and the original operation and pair")
	}

	if err := client.VerifyWallCredential(ctx, entry.Edit); err != nil {
		return "", err
	}

	var plan linkRepairPlan
	if json.Unmarshal(entry.Plan, &plan) != nil || plan.State == "" || plan.Previous == plan.Desired {
		return "", errHistoricalJournal
	}

	var proof string
	switch action {
	case "check":
	case "resume-web":
		challenge, err := entry.Edit.BrowserChallenge()
		if err != nil || complete == nil {
			return "", errors.New("VK browser CAPTCHA unavailable or expired; check status")
		}

		proof, err = complete(ctx, challenge)
		if errors.Is(err, vk.ErrWallCaptchaUnsupported) {
			entry.Edit.Stage = "unsupported"

			return "", errors.Join(vk.ErrWallCaptchaUnsupported, journal.save(*entry))
		}

		if err != nil || strings.TrimSpace(proof) == "" || !time.Now().Before(challenge.Until) {
			return "", errors.New("VK browser CAPTCHA closed, unsupported or expired; edit remains blocked")
		}
	case "retry":
		if entry.Edit.Stage != "sent" && (entry.Edit.Stage != "captcha" || time.Now().Before(entry.Edit.Challenge.Until)) {
			return "", errors.New("retry requires an expired CAPTCHA or an uncertain result")
		}
	default:
		return "", errors.New("unknown historical VK recovery action")
	}

	// Не держим блокировку поста во время ручной проверки.
	s := MigrationService{cfg: cfg, postRepo: posts}
	if idle, err := s.historicalLinksIdle(ctx); err != nil || !idle {
		return "", errors.New("historical VK recovery requires idle migration queues")
	}

	if blocked, err := posts.HasPendingDocumentSave(ctx, pair.TelegramChannelID, pair.VKGroupID); err != nil || blocked {
		return "", errors.New("check pending VK document operations first")
	}

	candidate := &repository.HistoricalLinkCandidate{PostID: entry.Post, CommentID: entry.Comment, Version: entry.Version, Plan: entry.Plan}
	attempt := historicalLinkAttempt{candidate: candidate, recovering: true}
	ctx = journal.checkpoint(ctx, entry, proof)
	_, _, err = attempt.repairLinkPlan(ctx, posts, comments, client, pair, entry.Post, entry.Comment, plan, action != "check")
	switch {
	case errors.Is(err, vk.ErrLinkRepairConflict):
		return "", errors.New("VK text, attachments or reply changed; historical edit remains blocked")
	case errors.Is(err, errHistoricalNotApplied):
		return "", errors.New("edit not applied; check status, use retry only for sent or expired")
	case err != nil:
		return "", fmt.Errorf("historical VK recovery failed at %s; check status before continuing", attempt.stage)
	}

	if err := journal.clear(); err != nil {
		return "", err
	}

	return "historical VK edit verified and recorded", nil
}

var errHistoricalNotApplied = errors.New("historical VK edit not applied")

func (attempt *historicalLinkAttempt) beginHistoricalEdit(ctx context.Context, mapping domain.ChannelMapping) (context.Context, *historicalEdit) {
	c := attempt.candidate
	entry := &historicalEdit{Operation: rand.Text(), Pair: mapping, Version: c.Version, Post: c.PostID, Comment: c.CommentID,
		Plan: c.Plan, Edit: vk.WallEditState{Method: historicalMethod(c.CommentID)}}

	return attempt.journal.checkpoint(ctx, entry, ""), entry
}
