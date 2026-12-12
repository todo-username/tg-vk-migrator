package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

func runAdoptDocumentGIF(ctx context.Context, log logger.Logger, args []string) error {
	flags := flag.NewFlagSet("adopt-document-gif", flag.ContinueOnError)
	var target service.DocumentCaptchaTarget
	documentTargetFlags(flags, &target)
	document := flags.String("document-id", "", "existing VK document owner_id_doc_id")
	originalPath := flags.String("original-token-file", "", "trusted VK ID token file from the original upload")
	activePath := flags.String("token-file", "", "active VK ID token file for the same account and application")
	keyPath := flags.String("journal-key", "", "existing document journal key")
	reviewed := flags.Bool("confirm-not-published", false, "confirm the VK thread was reviewed and the comment was not published")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *keyPath == "" || *originalPath == "" || *activePath == "" || !*reviewed {
		return errors.New("adopt-document-gif requires token files, journal key and --confirm-not-published")
	}
	ownerText, idText, _ := strings.Cut(*document, "_")
	owner, ownerErr := strconv.Atoi(ownerText)
	id, idErr := strconv.Atoi(idText)
	if ownerErr != nil || idErr != nil {
		return errors.New("document-id must have the form owner_id_doc_id")
	}

	original, err := vkid.LoadToken(*originalPath)
	if err != nil {
		return errors.New("original VK ID credential file unavailable")
	}
	active, err := vkid.LoadToken(*activePath)
	if err != nil || active.AccessToken == "" || !time.Now().Before(active.ExpiresAt) {
		return errors.New("active VK ID credential unavailable or expired")
	}
	if dsn := os.Getenv("DATABASE_URL"); dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer db.Close()

	limiter := ratelimiter.New(3)
	defer limiter.Stop()
	client := vk.NewClient(vk.StaticToken(active.AccessToken), limiter, log)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	err = service.AdoptDocumentGIF(ctx, repository.NewCommentRepository(db), service.NewDocumentJournal(*keyPath),
		target, owner, id, original, active, func(ctx context.Context, token *vkid.Token) error {
			return vkid.VerifyUser(ctx, &http.Client{Timeout: 30 * time.Second}, token)
		}, client.VerifyExistingGIF)
	if err != nil {
		return err
	}

	fmt.Println("Verified document is attached to the saved slot")

	return nil
}
