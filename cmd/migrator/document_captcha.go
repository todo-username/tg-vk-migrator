package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func runDocumentCaptcha(ctx context.Context, log logger.Logger, args []string) error {
	if len(args) == 0 {
		return errors.New("vk-document-captcha requires show, resume or rearm-legacy")
	}

	action := args[0]
	flags := flag.NewFlagSet("vk-document-captcha "+action, flag.ContinueOnError)
	var target service.DocumentCaptchaTarget
	flags.Int64Var(&target.Channel, "channel-id", 0, "Telegram channel ID")
	flags.Int64Var(&target.Group, "group-id", 0, "VK group ID")
	flags.Int64Var(&target.Post, "post-id", 0, "internal post ID")
	flags.Int64Var(&target.VKPost, "vk-post-id", 0, "VK post ID")
	flags.Int64Var(&target.Comment, "comment-id", 0, "internal comment ID")
	flags.IntVar(&target.TGPost, "tg-post-id", 0, "Telegram post message ID")
	flags.IntVar(&target.TGMedia, "tg-media-id", 0, "Telegram attachment message ID")
	flags.IntVar(&target.Index, "index", -1, "zero-based attachment slot")
	output := flags.String("challenge-file", "", "new private file for CAPTCHA image URL")
	confirmed := flags.Bool("accept-duplicate-risk", false, "confirm reviewed legacy reservation and accept residual duplicate risk")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	if flags.NArg() != 0 || (action != "show" && action != "resume" && action != "rearm-legacy") ||
		(action == "show" && *output == "") || (action == "rearm-legacy" && !*confirmed) {
		return errors.New("show requires --challenge-file; rearm-legacy requires --accept-duplicate-risk")
	}

	answer := ""
	if action == "resume" {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 256), 4096)
		if scanner.Scan() {
			answer = strings.TrimSpace(scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			return errors.New("could not read CAPTCHA answer from stdin")
		}
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	image, err := app.ManageDocumentCaptcha(runCtx, cfg, log, target, action, answer)
	if err != nil {
		return err
	}

	if action == "show" {
		f, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}

		_, writeErr := fmt.Fprintln(f, image)

		return errors.Join(writeErr, f.Close())
	}

	fmt.Println("VK document operation updated")

	return nil
}
