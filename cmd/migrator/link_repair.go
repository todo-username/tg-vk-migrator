package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/telegram-vk-migrator/internal/app"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/service"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func runLinkRepair(ctx context.Context, log logger.Logger, args []string) error {
	flags := flag.NewFlagSet("repair-link", flag.ContinueOnError)
	file := flags.String("request", "", "JSON file with the exact text and VK record")
	apply := flags.Bool("apply", false, "edit VK; defaults to dry-run")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *file == "" || flags.NArg() != 0 {
		return errors.New("usage: migrator repair-link --request <file.json> [--apply]")
	}
	input, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer input.Close()
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	var request service.LinkRepairRequest
	if err := decoder.Decode(&request); err != nil {
		return fmt.Errorf("read link repair request: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one link repair request")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	desired, state, changed, err := app.RepairPublishedLink(ctx, cfg, log, request, *apply)
	if err != nil {
		return err
	}
	if request.Conflict != nil {
		status := "preview"
		if *apply {
			status = "done"
			if changed {
				status = "waiting"
			}
		}

		return json.NewEncoder(os.Stdout).Encode(struct {
			Status    string `json:"status"`
			NeedsEdit bool   `json:"needs_edit"`
			VKState   string `json:"vk_state"`
		}{Status: status, NeedsEdit: changed, VKState: state})
	}

	return json.NewEncoder(os.Stdout).Encode(struct {
		DryRun      bool   `json:"dry_run"`
		NeedsChange bool   `json:"changed_or_would_change"`
		DesiredText string `json:"desired_text"`
		VKState     string `json:"vk_state"`
	}{DryRun: !*apply, NeedsChange: changed, DesiredText: desired, VKState: state})
}
