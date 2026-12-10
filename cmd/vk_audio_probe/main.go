package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

type options struct {
	stage, mode, target, file, state, label string
	live                                    bool
	group, peer, post, id                   int64
}

type savedCase struct {
	Group  int64               `json:"group_id"`
	Format string              `json:"format"`
	Bytes  int                 `json:"bytes"`
	Object vk.AudioProbeObject `json:"object"`
}

var caseName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func main() {
	var o options
	flag.StringVar(&o.stage, "stage", "A", "A: probe/read, B: upload, C: publish and read back")
	flag.StringVar(&o.mode, "mode", "doc", "B upload path: doc or voice")
	flag.StringVar(&o.target, "target", "post", "wall target: post or comment")
	flag.StringVar(&o.file, "file", "", "synthetic input file for B")
	flag.StringVar(&o.state, "state", "/probe/state", "private state directory")
	flag.StringVar(&o.label, "case", "", "unique experiment label for B/C")
	flag.BoolVar(&o.live, "live", false, "allow the selected stage to contact VK")
	flag.Int64Var(&o.group, "group", 0, "positive test community ID")
	flag.Int64Var(&o.peer, "peer", 0, "authorized test conversation peer ID for voice")
	flag.Int64Var(&o.post, "post", 0, "parent test post ID for comment")
	flag.Int64Var(&o.id, "id", 0, "post/comment ID for stage A readback")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := run(ctx, o, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func run(ctx context.Context, o options, out io.Writer) error {
	if !o.live {
		_, err := fmt.Fprintln(out, "Offline. Use -live with an explicit stage to contact VK.")

		return err
	}

	if o.group <= 0 || o.post < 0 || o.id < 0 ||
		(o.target != "post" && o.target != "comment") ||
		(o.stage != "A" && o.stage != "B" && o.stage != "C") {
		return errors.New("invalid stage, wall or target")
	}

	if (o.stage == "B" || o.stage == "C") && !caseName.MatchString(o.label) {
		return errors.New("B and C require a unique alphanumeric -case label (hyphen and underscore allowed)")
	}

	if o.target == "comment" && o.post == 0 && (o.stage == "C" || o.id != 0) {
		return errors.New("comment operations require -post")
	}

	var sample savedCase
	sample.Group = o.group
	var data []byte
	var mimeType string
	caseDir := filepath.Join(o.state, o.label)

	switch o.stage {
	case "B":
		if (o.mode != "doc" && o.mode != "voice") || (o.mode == "voice" && o.peer == 0) {
			return errors.New("use -mode doc or -mode voice with a test -peer")
		}
		sample.Format = strings.ToLower(filepath.Ext(o.file))

		if !caseName.MatchString(strings.TrimSuffix(filepath.Base(o.file), filepath.Ext(o.file))) {
			return errors.New("invalid fixture filename")
		}

		mimeType = map[string]string{
			".ogg": "audio/ogg", ".mp3": "audio/mpeg", ".m4a": "audio/mp4",
			".wav": "audio/wav", ".flac": "audio/flac",
		}[sample.Format]
		if mimeType == "" || (o.mode == "voice" && sample.Format != ".ogg") {
			return errors.New("choose a prepared audio fixture (OGG/Opus for voice)")
		}

		var err error
		data, err = readLimited(o.file, 128<<20)
		if err != nil || len(data) == 0 {
			return errors.New("could not read a nonempty audio fixture within the 128 MiB limit")
		}
		sample.Bytes = len(data)
	case "C":
		b, err := readLimited(filepath.Join(caseDir, "object.json"), 8192)
		if err != nil || json.Unmarshal(b, &sample) != nil || sample.Group != o.group || !sample.Object.Valid() {
			return errors.New("no usable stage B object for this test wall and case")
		}
	}

	tokens, err := tokenProvider()
	if err != nil {
		return err
	}

	probe := vk.AudioProbe{Client: vk.NewClient(tokens, ratelimiter.New(3), logger.NewLogger())}
	encoder := json.NewEncoder(out)

	var outputErr error
	emit := func(value any) {
		if err := encoder.Encode(value); err != nil {
			outputErr = errors.New("could not write diagnostic output")
		}
	}
	probe.Report = func(e vk.AudioProbeEvent) {
		emit(struct {
			vk.AudioProbeEvent
			Stage  string `json:"stage"`
			Case   string `json:"case,omitempty"`
			Format string `json:"format,omitempty"`
			Bytes  int    `json:"bytes,omitempty"`
		}{e, o.stage, o.label, sample.Format, sample.Bytes})
	}

	switch o.stage {
	case "A":
		if o.id > 0 {
			items, err := probe.ReadPublication(ctx, o.group, o.post, o.id, o.target)
			if err == nil {
				emit(map[string]any{"group_id": o.group, "target": o.target, "id": o.id, "attachments": items})
			}

			return errors.Join(err, outputErr)
		}

		audioErr := probe.CheckUploadServer(ctx, o.group, 0, "audio")
		docErr := probe.CheckUploadServer(ctx, o.group, 0, "doc")

		var voiceErr error
		if o.peer != 0 {
			voiceErr = probe.CheckUploadServer(ctx, o.group, o.peer, "voice")
		}

		return errors.Join(audioErr, docErr, voiceErr, outputErr)
	case "B":
		if err := os.MkdirAll(o.state, 0700); err != nil {
			return errors.New("could not create state directory")
		}

		if err := os.Mkdir(caseDir, 0700); err != nil {
			return errors.New("could not reserve case directory; inspect any previous result before repeating")
		}

		object, err := probe.Upload(ctx, o.group, o.peer, o.mode, filepath.Base(o.file), mimeType, data)
		if err != nil {
			return errors.Join(err, outputErr)
		}

		sample.Object = object
		emit(map[string]any{"group_id": o.group, "case": o.label, "saved_type": object.Type,
			"owner_id": object.OwnerID, "id": object.ID, "has_access_key": object.AccessKey != ""})

		payload, err := json.Marshal(sample)
		if err != nil {
			return errors.New("could not encode saved-object state")
		}

		if err := writeNew(filepath.Join(caseDir, "object.json"), payload); err != nil {
			return errors.New("could not record saved object locally; preserve its printed ID")
		}

		if object.Type == "doc" {
			hasKey, err := probe.LookupDocument(ctx, object)
			if err == nil {
				emit(map[string]any{"lookup_has_access_key": hasKey, "owner_id": object.OwnerID, "id": object.ID})
			}

			return errors.Join(err, outputErr)
		}

		return outputErr
	case "C":
		record := filepath.Join(caseDir, o.target+".json")
		if err := writeNew(record+".attempt", nil); err != nil {
			return errors.New("publication already attempted or record cannot be written; inspect before repeating")
		}

		id, err := probe.Publish(ctx, o.group, o.post, o.target, o.label, sample.Object)
		if err != nil {
			return errors.Join(err, outputErr)
		}

		identity := map[string]any{"group_id": o.group, "target": o.target, "parent_post_id": o.post, "id": id}
		emit(identity)
		payload, _ := json.Marshal(identity)
		recordErr := writeNew(record, payload)
		items, err := probe.ReadPublication(ctx, o.group, o.post, id, o.target)
		if err == nil {
			identity["attachments"] = items
			matched := false
			for _, item := range items {
				if item.ID == sample.Object.ID && item.OwnerID == sample.Object.OwnerID && item.Type == sample.Object.Type {
					matched = true
				}
			}
			identity["same_object_and_type"] = matched
			emit(identity)

			if !matched {
				err = errors.New("published attachment identity or type did not match the saved object")
			}
		}

		if recordErr != nil {
			recordErr = errors.New("could not record publication ID locally; preserve printed ID")
		}

		return errors.Join(err, recordErr, outputErr)
	}

	return nil
}

func tokenProvider() (vk.TokenProvider, error) {
	file := os.Getenv("VK_TOKEN_FILE")
	if file == "" {
		file = "session/vk_token.json"
	}

	if _, err := os.Stat(file); !os.IsNotExist(err) {
		source, err := vkid.NewTokenSource(file)
		if err != nil {
			return nil, errors.New("could not load VK ID token file")
		}

		return source, nil
	}

	if token := os.Getenv("VK_ACCESS_TOKEN"); token != "" {
		return vk.StaticToken(token), nil
	}

	return nil, errors.New("VK credentials unavailable")
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds limit")
	}

	return data, err
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)

	return errors.Join(err, f.Sync(), f.Close())
}
