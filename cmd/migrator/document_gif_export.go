package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/internal/service"
)

func runExportDocumentGIF(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("export-document-gif", flag.ContinueOnError)
	var target service.DocumentCaptchaTarget
	documentTargetFlags(flags, &target)
	input := flags.String("input", "", "local MP4 file or WebM sticker")
	output := flags.String("output", "", "new private GIF file")
	keyPath := flags.String("journal-key", "", "path to the existing document journal key")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *input == "" || *output == "" || *keyPath == "" {
		return errors.New("export-document-gif requires --input, --output and --journal-key")
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer db.Close()

	report, err := service.ExportDocumentGIF(ctx, repository.NewCommentRepository(db),
		service.NewDocumentJournal(*keyPath), target, *input, *output)
	if err != nil {
		return err
	}

	fmt.Println(report)

	return nil
}
