package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

type options struct {
	mode, state string
	group, poll int64
	live        bool
}

func main() {
	var o options
	flag.StringVar(&o.mode, "mode", "inspect", "inspect, without-text, or with-text")
	flag.StringVar(&o.state, "state-dir", "/root/session", "existing persistent private directory for experiment receipts")
	flag.Int64Var(&o.group, "group", 0, "positive VK community ID")
	flag.Int64Var(&o.poll, "poll", 0, "existing VK poll ID for inspect mode")
	flag.BoolVar(&o.live, "live", false, "contact VK and allow writes in publication modes")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := run(ctx, o, os.Stdout, logger.NewLogger()); err != nil {
		fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func run(ctx context.Context, o options, out io.Writer, log logger.Logger) error {
	if !o.live {
		_, err := fmt.Fprintln(out, "Offline. Use -live to run the selected experiment.")

		return err
	}

	if o.group <= 0 {
		return errors.New("use a positive -group ID")
	}

	switch o.mode {
	case "inspect":
		if o.poll <= 0 {
			return errors.New("inspect requires a positive -poll ID")
		}
	case "with-text", "without-text":
		if o.poll != 0 {
			return errors.New("publication modes accept only newly created test polls")
		}
	default:
		return errors.New("choose -mode inspect, without-text or with-text")
	}

	tokens, err := tokenProvider()
	if err != nil {
		return err
	}

	client := vk.NewPollProbeClient(tokens, ratelimiter.New(3), log)
	if o.mode == "inspect" {
		if err := client.InspectWallPoll(ctx, o.group, o.poll); err != nil {
			return fmt.Errorf("polls.getById: %s", vk.PollProbeFailure(err, false))
		}
		_, err := fmt.Fprintf(out, "polls.getById confirmed owner_id=%d poll_id=%d\n", -o.group, o.poll)

		return err
	}

	prefix := filepath.Join(o.state, fmt.Sprintf("vk-poll-probe-%d-%s", o.group, o.mode))
	pollID, err := runOperation(prefix+".poll", "polls.create", "", out, func() (int64, error) {
		attachment, err := client.CreatePoll(ctx, o.group, "Диагностический опрос VK", []string{"Вариант 1", "Вариант 2"}, false, true, false, 0)
		if err != nil {
			return 0, err
		}
		_, rawID, _ := strings.Cut(attachment, "_")

		return strconv.ParseInt(rawID, 10, 64)
	})
	if err != nil {
		return err
	}

	attachment := fmt.Sprintf("poll%d_%d", -o.group, pollID)
	guidHash := sha256.Sum256([]byte("tg-vk-migrator poll probe " + attachment))
	guid := fmt.Sprintf("%x", guidHash[:16])

	text := ""
	if o.mode == "with-text" {
		text = "Диагностическая публикация VK"
	}

	postID, err := runOperation(prefix+".wall", "wall.post", guid, out, func() (int64, error) {
		return client.CreatePost(ctx, o.group, text, []string{attachment}, guid, false)
	})
	if err != nil {
		return err
	}

	if err := client.VerifyWallPoll(ctx, o.group, postID, attachment); err != nil {
		return fmt.Errorf("wall.getById did not verify %s in post %d_%d: %s", attachment, -o.group, postID, vk.PollProbeFailure(err, false))
	}
	_, err = fmt.Fprintf(out, "wall.getById confirmed %s in post %d_%d\n", attachment, -o.group, postID)

	return err
}

func tokenProvider() (vk.TokenProvider, error) {
	file := os.Getenv("VK_TOKEN_FILE")
	if file == "" {
		file = "session/vk_token.json"
	}

	if _, err := os.Stat(file); !os.IsNotExist(err) {
		source, err := vkid.NewTokenSource(file)
		if err != nil {
			return nil, errors.New("could not load existing VK ID authorization")
		}

		return source, nil
	}

	if token := os.Getenv("VK_ACCESS_TOKEN"); token != "" {
		return vk.StaticToken(token), nil
	}

	return nil, errors.New("existing VK authorization is unavailable")
}

// Перед каждым запросом записи в VK сохраняется исключительная отметка о попытке.
// Подтверждённый ID позволяет продолжить при следующем запуске.
// Попытка без квитанции блокирует повторную запись.
func runOperation(path, method, attempt string, out io.Writer, operation func() (int64, error)) (int64, error) {
	receipt := path + ".id"
	saved, err := os.ReadFile(receipt)
	if err == nil {
		id, err := strconv.ParseInt(strings.TrimSpace(string(saved)), 10, 64)
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("%s: invalid saved ID; inspect the experiment files", method)
		}
		fmt.Fprintf(out, "%s reused id=%d\n", method, id)

		return id, nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("%s: could not read saved ID", method)
	}

	if err := reserveAttempt(path+".attempt", attempt); err != nil {
		if errors.Is(err, os.ErrExist) {
			return 0, fmt.Errorf("%s: previous attempt has no available receipt; inspect its result before any further writes", method)
		}

		return 0, fmt.Errorf("%s: could not persist reservation; request not sent", method)
	}

	id, err := operation()
	if err != nil {
		return 0, fmt.Errorf("%s: %s", method, vk.PollProbeFailure(err, true))
	}

	fmt.Fprintf(out, "%s confirmed id=%d\n", method, id)

	if err := saveReceipt(receipt, id); err != nil {
		return 0, fmt.Errorf("%s: could not persist confirmed ID %d; preserve it for reconciliation", method, id)
	}

	return id, nil
}

func reserveAttempt(path, data string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(file, data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}

	return syncDirectory(filepath.Dir(path))
}

func saveReceipt(path string, id int64) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".vk-poll-probe-id-*")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, err = fmt.Fprintln(file, id)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}

	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}

	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}
