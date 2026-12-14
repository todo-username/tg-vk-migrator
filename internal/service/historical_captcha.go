package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"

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

func (entry *historicalEdit) status(archived bool) string {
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

	if archived {
		stage, next = "archived", "restore"
	} else if entry.Hold {
		stage, next = "hold", "release only after VK restrictions are resolved"
	}

	return fmt.Sprintf("operation=%s channel=%d group=%d version=%d vk_post_id=%d vk_comment_id=%d method=%s stage=%s reason=%s vkid_bound=%t next=%s",
		entry.Operation, entry.Pair.TelegramChannelID, entry.Pair.VKGroupID, entry.Version, entry.Post, entry.Comment, entry.Edit.Method, stage, entry.Reason,
		entry.Edit.UserID > 0 && entry.Edit.Application != "", next)
}

func ManageHistoricalCaptcha(ctx context.Context, cfg *config.Config, posts *repository.PostRepository, comments *repository.CommentRepository,
	client *vk.Client, key *DocumentJournal, cmd HistoricalCaptchaCommand, complete CompleteBrowserCaptcha) (string, error) {
	if err := cmd.Validate(); err != nil {
		return "", err
	}

	action, operation := cmd.Action, cmd.Operation
	journal, err := key.lockHistorical()
	if err != nil {
		return "", err
	}
	defer journal.dir.Close()

	entry, err := journal.read()
	if err != nil {
		return "", err
	}

	if action == "restore" || action == "status" && operation != "" && (entry == nil || entry.Operation != operation) {
		if action == "restore" && entry != nil {
			return "", errors.New("resolve the active historical operation first")
		}

		archive, err := journal.archive(operation)
		if err != nil {
			return "", err
		}

		entry, err = archive.read()
		if err != nil || entry == nil || entry.Operation != operation || !entry.Hold {
			return "", errors.New("cannot verify archived historical operation")
		}

		if action == "status" {
			return entry.status(true), nil
		}
	}

	if entry == nil {
		if action != "status" {
			return "", errors.New("no blocked historical VK edit")
		}

		return "no blocked historical VK edit", nil
	}

	if action == "status" {
		return entry.status(false), nil
	}

	pair := entry.Pair
	if !cfg.VKRepairHistoricalLinks || cfg.VKRepairHistoricalLinksDryRun || operation != entry.Operation ||
		pair.VKGroupID <= 0 || cfg.ChannelMappings[pair.TelegramChannelID] != pair.VKGroupID ||
		entry.Edit.Method != historicalMethod(entry.Comment) {
		return "", errors.New("historical VK recovery requires true mode and the original operation and pair")
	}

	var plan linkRepairPlan
	if json.Unmarshal(entry.Plan, &plan) != nil || plan.State == "" || plan.Previous == plan.Desired {
		return "", errHistoricalJournal
	}

	switch action {
	case "quarantine", "release", "restore":
		return journal.administer(ctx, posts, comments, entry, cmd)
	}

	if client == nil {
		return "", errors.New("VK credential unavailable")
	}

	if action == "bind" {
		if err := client.BindWallCredential(ctx, &entry.Edit); err != nil {
			return "", err
		}

		if err := journal.save(*entry); err != nil {
			return "", err
		}

		return "original VK ID identity bound; no VK request sent", nil
	}

	if entry.Hold && action != "check" {
		return "", errors.New("quarantined operation permits verification only")
	}

	if action == "retry" || action == "renew" {
		if entry.Edit.Stage != "sent" && (entry.Edit.Stage != "captcha" || time.Now().Before(entry.Edit.Challenge.Until)) {
			return "", errors.New("retry or renew requires an expired CAPTCHA or an uncertain result")
		}
	}

	if err := client.VerifyWallCredential(ctx, &entry.Edit, action); err != nil {
		return "", err
	}

	var proof string
	if action == "resume-web" {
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
	}

	// Не держим блокировку поста во время ручной проверки.
	s := MigrationService{cfg: cfg, postRepo: posts}
	if idle, err := s.historicalLinksIdle(ctx); err != nil || !idle {
		return "", errors.New("historical VK recovery requires idle migration queues")
	}

	if blocked, err := posts.HasPendingDocumentSave(ctx, pair.TelegramChannelID, pair.VKGroupID); err != nil || blocked {
		return "", errors.New("check pending VK document operations first")
	}

	candidate := entry.candidate()
	attempt := historicalLinkAttempt{candidate: candidate, recovering: true, hold: entry.Hold}
	if action == "retry" || action == "renew" {
		ctx = vk.WithHistoricalCommentEditability(ctx)
	}

	ctx = journal.checkpoint(ctx, entry, proof)
	_, _, err = attempt.repairLinkPlan(ctx, posts, comments, client, pair, entry.Post, entry.Comment, plan, action != "check")
	switch {
	case errors.Is(err, vk.ErrLinkRepairConflict):
		return "", errors.New("VK text, attachments or reply changed; historical edit remains blocked")
	case errors.Is(err, vk.ErrHistoricalCommentEditUnavailable):
		return "", errors.New("VK did not confirm that the comment can be edited; no edit was sent; historical edit remains blocked")
	case errors.Is(err, errHistoricalNotApplied):
		return "", errors.New("edit not applied; check status before retry or renew")
	case err != nil:
		return "", historicalCaptchaRecoveryError(action, attempt.stage, err)
	}

	if entry.Hold {
		return "VK result matches; quarantine and global hold retained", nil
	}

	if err := journal.clear(); err != nil {
		return "", err
	}

	return "historical VK edit verified and recorded", nil
}

var errHistoricalNotApplied = errors.New("historical VK edit not applied")

func historicalCaptchaRecoveryError(action, stage string, cause error) error {
	if (action != "renew" && action != "retry") || stage != "vk_apply" {
		return fmt.Errorf("historical VK recovery failed at %s; check status before continuing", stage)
	}

	var code api.ErrorType
	var captcha *vk.CaptchaError
	switch {
	case errors.As(cause, &captcha):
		code = api.ErrCaptcha
	case !errors.As(cause, &code) || code == api.ErrNoType:
		return fmt.Errorf("historical VK recovery failed at %s; check status before continuing", stage)
	}

	// Описание зависит только от кода, поскольку исходный ответ может содержать секреты.
	description := "request failed"
	switch code {
	case api.ErrAuth:
		description = "authorization failed"
	case api.ErrTooMany:
		description = "too many requests"
	case api.ErrCaptcha:
		description = "manual CAPTCHA required"
	case api.ErrAccess:
		description = "access denied"
	case api.ErrParam:
		description = "invalid request parameters"
	}

	return fmt.Errorf("historical VK recovery failed at %s (VK API %d: %s); check status before continuing", stage, code, description)
}

func (attempt *historicalLinkAttempt) beginHistoricalEdit(ctx context.Context, mapping domain.ChannelMapping) (context.Context, *historicalEdit) {
	c := attempt.candidate
	entry := &historicalEdit{Operation: rand.Text(), Pair: mapping, Version: c.Version, Post: c.PostID, Comment: c.CommentID,
		Plan: c.Plan, Edit: vk.WallEditState{Method: historicalMethod(c.CommentID)}}

	return attempt.journal.checkpoint(ctx, entry, ""), entry
}

type HistoricalCaptchaCommand struct {
	Action, Operation, Reason string
	Confirm, PlatformClear    bool
}

func (cmd HistoricalCaptchaCommand) Offline() bool {
	switch cmd.Action {
	case "status", "quarantine", "release", "restore":
		return true
	}

	return false
}

func (cmd HistoricalCaptchaCommand) Validate() error {
	switch cmd.Action {
	case "status":
		return nil
	case "release":
		if !cmd.PlatformClear {
			return errors.New("release requires --confirm-platform-clear after VK restrictions are resolved")
		}
	case "quarantine", "restore", "renew":
		if !cmd.Confirm {
			return errors.New("this operation requires --confirm")
		}
	case "bind", "check", "resume-web", "retry":
	default:
		return errors.New("unknown historical CAPTCHA action")
	}

	if cmd.Action == "renew" && !cmd.PlatformClear {
		return errors.New("renew requires --confirm-platform-clear")
	}

	if cmd.Action == "quarantine" {
		switch cmd.Reason {
		case "text", "attachments", "reply", "unsupported", "authorization", "uncertain":
		default:
			return errors.New("provide --reason text, attachments, reply, unsupported, authorization or uncertain")
		}
	}

	if cmd.Operation == "" {
		return errors.New("provide --operation from vk-historical-captcha status")
	}

	return nil
}

func (j *historicalJournal) administer(ctx context.Context, posts *repository.PostRepository, comments *repository.CommentRepository,
	entry *historicalEdit, cmd HistoricalCaptchaCommand) (string, error) {
	pair := entry.Pair
	id, _, err := posts.LinkRepairRecord(ctx, pair, entry.Post, entry.Comment)
	if err != nil {
		return "", errors.New("cannot verify original historical record")
	}

	_, unlock, err := comments.LockPost(ctx, id)
	if err != nil {
		return "", errors.New("cannot lock original historical record")
	}
	defer unlock()

	if locked, _, err := posts.LinkRepairRecord(ctx, pair, entry.Post, entry.Comment); err != nil || locked != id {
		return "", errors.New("historical record changed while locking")
	}

	archive, err := j.archive(entry.Operation)
	if err != nil {
		return "", err
	}

	candidate := entry.candidate()
	if cmd.Action == "quarantine" {
		if entry.Hold && entry.Reason != cmd.Reason {
			return "", errors.New("quarantine reason already recorded")
		}

		// Записываем причину после проверки плана, до COMMIT. При сбое глобальная блокировка остаётся.
		err := posts.QuarantineHistoricalEdit(ctx, pair, candidate, func() error {
			entry.Hold, entry.Reason = true, cmd.Reason

			return j.save(*entry)
		})
		if err != nil {
			return "", err
		}

		return "quarantined; historical edits paused until platform clearance", nil
	}

	if !entry.Hold || entry.Reason == "" {
		return "", errors.New("quarantine this operation first")
	}

	if err := posts.QuarantineHistoricalEdit(ctx, pair, candidate, nil); err != nil {
		return "", err
	}

	if cmd.Action == "release" {
		if err := j.move(archive); err != nil {
			return "", err
		}

		return "other historical edits released; this operation remains quarantined", nil
	}

	if err := archive.move(j); err != nil {
		return "", err
	}

	entry.Hold = false
	if err := j.save(*entry); err != nil {
		return "", err
	}

	return "manual recovery restored; run check before continuing", nil
}

func (entry *historicalEdit) candidate() *repository.HistoricalLinkCandidate {
	return &repository.HistoricalLinkCandidate{PostID: entry.Post, CommentID: entry.Comment, Version: entry.Version, Plan: entry.Plan}
}
