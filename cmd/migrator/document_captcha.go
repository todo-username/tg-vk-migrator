package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func runDocumentCaptcha(ctx context.Context, log logger.Logger, args []string) error {
	if len(args) == 0 {
		return errors.New("vk-document-captcha requires status, show, resume, resume-web, refresh-challenge or rearm-legacy")
	}

	action := args[0]
	flags := flag.NewFlagSet("vk-document-captcha "+action, flag.ContinueOnError)
	var target service.DocumentCaptchaTarget
	documentTargetFlags(flags, &target)
	output := flags.String("challenge-file", "", "new private file for CAPTCHA URL")
	confirmed := flags.Bool("accept-duplicate-risk", false, "confirm reviewed reservation and accept residual duplicate risk")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	if flags.NArg() != 0 {
		return errors.New("unexpected document CAPTCHA arguments")
	}
	switch action {
	case "status", "resume", "resume-web":
	case "show":
		if *output == "" {
			return errors.New("show requires --challenge-file")
		}
	case "refresh-challenge", "rearm-legacy":
		if !*confirmed {
			return fmt.Errorf("%s requires --accept-duplicate-risk", action)
		}
	default:
		return errors.New("unknown document CAPTCHA action")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	link, err := app.ManageDocumentCaptcha(runCtx, cfg, log, target, action, "", runBrowserCaptcha)
	if err != nil {
		return err
	}

	if action == "status" {
		fmt.Println(link)

		return nil
	}

	if action == "show" {
		f, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}

		_, writeErr := fmt.Fprintln(f, link)

		return errors.Join(writeErr, f.Close())
	}

	fmt.Println("VK document operation updated")

	return nil
}

func documentTargetFlags(flags *flag.FlagSet, target *service.DocumentCaptchaTarget) {
	flags.Int64Var(&target.Channel, "channel-id", 0, "Telegram channel ID")
	flags.Int64Var(&target.Group, "group-id", 0, "VK group ID")
	flags.Int64Var(&target.Post, "post-id", 0, "internal post ID")
	flags.Int64Var(&target.VKPost, "vk-post-id", 0, "VK post ID")
	flags.Int64Var(&target.Comment, "comment-id", 0, "internal comment ID")
	flags.IntVar(&target.TGPost, "tg-post-id", 0, "Telegram post message ID")
	flags.IntVar(&target.TGMedia, "tg-media-id", 0, "Telegram attachment message ID")
	flags.IntVar(&target.Index, "index", -1, "zero-based attachment slot")
}

func runHistoricalCaptcha(ctx context.Context, log logger.Logger, args []string) error {
	if len(args) == 0 {
		return errors.New("vk-historical-captcha requires status, bind, check, resume-web, retry, renew, quarantine, release or restore")
	}

	cmd := service.HistoricalCaptchaCommand{Action: args[0]}
	flags := flag.NewFlagSet("vk-historical-captcha", flag.ContinueOnError)
	flags.StringVar(&cmd.Operation, "operation", "", "operation ID from status")
	flags.StringVar(&cmd.Reason, "reason", "", "quarantine reason code")
	flags.BoolVar(&cmd.Confirm, "confirm", false, "confirm quarantine, restore or fresh edit after VK ID refresh")
	flags.BoolVar(&cmd.PlatformClear, "confirm-platform-clear", false, "confirm VK restrictions have been resolved")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return errors.New("invalid historical CAPTCHA arguments")
	}

	if err := cmd.Validate(); err != nil {
		return err
	}

	load := config.Load
	if cmd.Offline() {
		load = config.LoadHistoricalJournal
	}

	cfg, err := load()
	if err != nil {
		return errors.New("invalid migrator configuration")
	}

	runCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	message, err := app.ManageHistoricalCaptcha(runCtx, cfg, log, cmd, runBrowserCaptcha)
	if err != nil {
		return err
	}

	fmt.Println(message)

	return nil
}
