package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type DocumentJournal struct{ keyPath string }

func NewDocumentJournal(keyPath string) *DocumentJournal {
	return &DocumentJournal{keyPath: keyPath}
}

func (s *MigrationService) SetDocumentJournal(journal *DocumentJournal) {
	s.documentJournal = journal
}

func (j *DocumentJournal) cipher() (cipher.AEAD, error) {
	f, err := os.Open(j.keyPath)
	if err != nil {
		return nil, errors.New("VK document journal key is unavailable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != 32 {
		return nil, errors.New("VK document journal key must be a private 32-byte file (0600)")
	}

	key := make([]byte, 32)
	if _, err := io.ReadFull(f, key); err != nil {
		return nil, errors.New("cannot read VK document journal key")
	}

	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

func documentJournalBinding(group, id int64, slot string) []byte {
	return []byte(fmt.Sprintf("vk-docs-save-v1/%d/%d/%s", group, id, slot))
}

func (j *DocumentJournal) Writer(repo *repository.CommentRepository, group, id int64, slot string) func(context.Context, vk.DocumentSaveState) error {
	return func(ctx context.Context, state vk.DocumentSaveState) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		box, err := j.cipher()
		if err != nil {
			return err
		}

		data, err := json.Marshal(state)
		if err != nil {
			return errors.New("cannot serialize VK document checkpoint")
		}

		nonce := make([]byte, box.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return err
		}

		sealed := box.Seal(nonce, nonce, data, documentJournalBinding(group, id, slot))

		return repo.StoreDocumentSave(ctx, id, slot, base64.RawStdEncoding.EncodeToString(sealed))
	}
}

func (j *DocumentJournal) read(ctx context.Context, repo *repository.CommentRepository, group, id int64, slot string) (vk.DocumentSaveState, error) {
	sealed, err := repo.ReadDocumentSave(ctx, id, slot)
	if err != nil {
		return vk.DocumentSaveState{}, err
	}

	return j.open(sealed, group, id, slot)
}

func (j *DocumentJournal) open(sealed string, group, id int64, slot string) (vk.DocumentSaveState, error) {
	var state vk.DocumentSaveState
	if sealed == "" {
		return state, errors.New("legacy reservation has no saved docs.save request")
	}

	box, err := j.cipher()
	if err != nil {
		return state, err
	}

	data, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(data) < box.NonceSize() {
		return state, errors.New("invalid VK document checkpoint")
	}

	nonce := data[:box.NonceSize()]
	plain, err := box.Open(nil, nonce, data[box.NonceSize():], documentJournalBinding(group, id, slot))
	if err != nil || json.Unmarshal(plain, &state) != nil {
		return vk.DocumentSaveState{}, errors.New("cannot authenticate VK document checkpoint")
	}

	return state, nil
}

type DocumentCaptchaTarget struct {
	Channel, Group, Post, VKPost, Comment int64
	TGPost, TGMedia, Index                int
}

type CompleteBrowserCaptcha func(context.Context, vk.DocumentBrowserChallenge) (string, error)

func ManageDocumentCaptcha(ctx context.Context, posts *repository.PostRepository, comments *repository.CommentRepository,
	client *vk.Client, journal *DocumentJournal, target DocumentCaptchaTarget, action, answer string, complete ...CompleteBrowserCaptcha) (string, error) {
	if target.Channel == 0 || target.Group <= 0 || target.Post <= 0 || target.VKPost <= 0 || target.Comment <= 0 ||
		target.TGPost <= 0 || target.TGMedia <= 0 || target.Index < 0 {
		return "", errors.New("exact channel, group, post, comment and slot identifiers required")
	}

	post, err := posts.GetByTelegramMessage(ctx, target.Channel, target.Group, target.TGPost)
	if err != nil || post.ID != target.Post || post.VKPostID != target.VKPost {
		return "", errors.New("document CAPTCHA target does not match the saved post")
	}

	locked, unlock, err := comments.LockPost(ctx, post.ID)
	if err != nil {
		return "", err
	}
	defer unlock()
	repo := locked.(*repository.CommentRepository)
	rows, err := repo.GetAllByPostID(ctx, post.ID)
	if err != nil {
		return "", err
	}

	i := slices.IndexFunc(rows, func(c *domain.Comment) bool { return c.ID == target.Comment })
	if i < 0 || rows[i].VKPublicationPending || rows[i].Status == domain.StatusCompleted ||
		(rows[i].TelegramMessageID != target.TGMedia && !slices.Contains(rows[i].TelegramAlbumIDs, target.TGMedia)) {
		return "", errors.New("comment or attachment does not belong to an unresolved upload in this post")
	}

	slot := fmt.Sprintf("%d:%d", target.TGMedia, target.Index)
	if action == "rearm-legacy" {
		if _, err := journal.cipher(); err != nil {
			return "", err
		}

		return "", repo.RearmLegacyCommentDocument(ctx, target.Comment, slot)
	}

	state, err := journal.read(ctx, repo, target.Group, target.Comment, slot)
	if err != nil {
		return "", err
	}

	if action == "show" {
		return vk.DocumentCaptchaLink(state)
	}
	if action == "status" {
		stage := state.Stage
		switch stage {
		case "captcha", "sent", "receipt":
		default:
			stage = "unknown"
		}

		_, challengeErr := state.BrowserChallenge()

		return fmt.Sprintf("stage=%s refresh_used=%t browser_ready=%t", stage, state.RefreshUsed, challengeErr == nil), nil
	}

	store := journal.Writer(repo, target.Group, target.Comment, slot)
	var attachment string
	switch action {
	case "refresh-challenge":
		attachment, err = client.RefreshDocumentChallenge(ctx, target.Group, state, store)
	case "resume-web":
		if len(complete) != 1 || complete[0] == nil {
			return "", errors.New("browser CAPTCHA handler is unavailable")
		}
		challenge, err := state.BrowserChallenge()
		if err != nil {
			return "", err
		}

		proof, err := complete[0](ctx, challenge)
		if err != nil {
			return "", err
		}

		attachment, err = client.ResumeBrowserDocumentSave(ctx, target.Group, state, proof, store)
		if err != nil {
			return "", err
		}
	case "resume":
		attachment, err = client.ResumeDocumentSave(ctx, target.Group, state, answer, store)
	default:
		return "", errors.New("unknown document CAPTCHA action")
	}
	if err != nil {
		return "", err
	}

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return "", repo.SaveCommentMediaUpload(saveCtx, target.Comment, slot, attachment)
}
