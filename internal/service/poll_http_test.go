package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

type pollHTTPConnector struct {
	driver.Connector
	db *pollHTTPSQL
}

func (c pollHTTPConnector) Connect(context.Context) (driver.Conn, error) { return c.db, nil }

type pollHTTPSQL struct {
	roundPostSQL
	pollState
}

func (d *pollHTTPSQL) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "SELECT vk_poll_attachment FROM posts") {
		return &roundPostRow{value: d.attachment}, nil
	}
	return d.roundPostSQL.QueryContext(ctx, query, args)
}

func (d *pollHTTPSQL) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.Contains(query, "SET vk_poll_pending=TRUE"):
		if d.pollState.pending || d.attachment != "" {
			return driver.RowsAffected(0), nil
		}
		d.pollState.pending = true
	case strings.Contains(query, "SET vk_poll_attachment=$2"):
		if !d.pollState.pending {
			return driver.RowsAffected(0), nil
		}
		d.attachment = args[1].Value.(string)
		d.pollState.pending = false
	default:
		return d.roundPostSQL.ExecContext(ctx, query, args)
	}
	return driver.RowsAffected(1), nil
}

type pollHTTPMedia struct {
	mediaRepository
	items []*domain.Media
}

func (m pollHTTPMedia) GetByPostID(context.Context, int64) ([]*domain.Media, error) {
	return m.items, nil
}

func TestMigratePollHTTP(t *testing.T) {
	for _, tc := range []struct {
		name            string
		text            string
		wantText        string
		quiz            bool
		noPoll          bool
		anonymous       bool
		multiple        bool
		disableRevoting bool
		media           bool
		endDate         int64
		first           string
		saved           bool
		want            []string
	}{
		{name: "quiz without text", quiz: true, wantText: "Опрос", want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "quiz with original caption", quiz: true, text: "  Выберите ответ.  ", wantText: "  Выберите ответ.  ",
			anonymous: true, disableRevoting: true, endDate: 2100000000,
			want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "public without text", wantText: "Опрос", want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "anonymous with whitespace", text: " \t\n\u00a0", wantText: "Опрос", anonymous: true, want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "multiple and timed with photo and caption", text: "  Выберите ответ.\nСпасибо!  ", wantText: "  Выберите ответ.\nСпасибо!  ", multiple: true, media: true, endDate: 2100000000, want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "revoting disabled", wantText: "Опрос", disableRevoting: true,
			want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById"}},
		{name: "saved poll ignores revoting restriction", wantText: "Опрос", disableRevoting: true, first: "wrong revoting flag", saved: true,
			want: []string{"polls.getById", "polls.getById", "wall.post", "wall.getById"}},
		{name: "ordinary photo without text", noPoll: true, media: true, want: []string{"wall.post"}},
		{name: "ordinary post with text", noPoll: true, text: "Обычная запись", wantText: "Обычная запись", want: []string{"wall.post"}},
		{name: "error 100 with saved poll and restart", wantText: "Опрос", first: "reject wall", saved: true,
			want: []string{"polls.getById", "wall.post", "polls.getById", "wall.post", "wall.getById"}},
		{name: "wrong poll on published wall post and restart", wantText: "Опрос", first: "wrong poll",
			want: []string{"polls.create", "polls.getById", "wall.post", "wall.getById", "wall.getById"}},
		{name: "unknown polls.create", first: "lose poll response", want: []string{"polls.create"}},
		{name: "unknown wall.post", wantText: "Опрос", first: "lose wall response", want: []string{"polls.create", "polls.getById", "wall.post"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const attachment = "poll-9_42"
			const guid = "tg14_9"
			database := &pollHTTPSQL{roundPostSQL: roundPostSQL{t: t, guid: guid}}
			if tc.saved {
				database.attachment = attachment
			}
			db := sql.OpenDB(pollHTTPConnector{db: database})
			defer db.Close()
			log := &audioUploadLog{}
			media := pollHTTPMedia{}
			wantAttachments := attachment
			if tc.noPoll {
				wantAttachments = ""
			}
			if tc.media {
				media.items = []*domain.Media{{Status: domain.StatusCompleted, VKAttachmentType: "photo", VKAttachmentID: "-9_70"}}
				wantAttachments = "photo-9_70"
				if !tc.noPoll {
					wantAttachments += "," + attachment
				}
			}
			var mu sync.Mutex
			var calls []string
			var createdPosts int
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				method := strings.TrimPrefix(r.URL.Path, "/method/")
				calls = append(calls, method)
				if r.FormValue("v") != "5.199" {
					t.Errorf("%s unexpected API version", method)
				}
				w.Header().Set("Content-Type", "application/json")
				switch method {
				case "polls.create":
					wantDate := ""
					if tc.endDate > 0 {
						wantDate = strconv.FormatInt(tc.endDate, 10)
					}
					flag := func(v bool) string {
						if v {
							return "1"
						}
						return "0"
					}
					wantDisable := ""
					if tc.disableRevoting {
						wantDisable = "1"
					}
					for key, want := range map[string]string{
						"owner_id": "-9", "question": "Чай?", "add_answers": `["Да, пожалуйста","Нет"]`,
						"is_anonymous": flag(tc.anonymous), "is_multiple": flag(tc.multiple), "end_date": wantDate, "disable_unvote": wantDisable,
					} {
						if got := r.FormValue(key); got != want {
							t.Errorf("polls.create %s=%q, want %q", key, got, want)
						}
					}
					if tc.first == "lose poll response" {
						fmt.Fprint(w, "{")
						return
					}
					fmt.Fprint(w, `{"response":{"id":42,"owner_id":-9}}`)
				case "polls.getById":
					if r.FormValue("owner_id") != "-9" || r.FormValue("poll_id") != "42" || r.FormValue("is_board") != "0" {
						t.Error("polls.getById requested the wrong poll")
					}
					disableRevoting := tc.disableRevoting && !(tc.first == "wrong revoting flag" && len(calls) == 1)
					fmt.Fprintf(w, `{"response":{"id":42,"owner_id":-9,"question":"Чай?","answers":[{"text":"Да, пожалуйста"},{"text":"Нет"}],"anonymous":%t,"multiple":%t,"end_date":%d,"disable_unvote":%t}}`,
						tc.anonymous, tc.multiple, tc.endDate, disableRevoting)
				case "wall.post":
					if got := r.FormValue("message"); got != tc.wantText {
						t.Errorf("wall.post message = %q, want %q", got, tc.wantText)
					}
					if r.FormValue("attachments") != wantAttachments || r.FormValue("owner_id") != "-9" ||
						r.FormValue("from_group") != "1" || r.FormValue("guid") != guid {
						t.Error("wall.post lost poll identity or changed the publication parameters")
					}
					if tc.first == "reject wall" && len(calls) == 2 {
						fmt.Fprint(w, `{"error":{"error_code":100,"error_msg":"One of the parameters specified was missing or invalid: attachments"}}`)
						return
					}
					createdPosts++
					if tc.first == "lose wall response" {
						fmt.Fprint(w, "{")
						return
					}
					fmt.Fprint(w, `{"response":{"post_id":58}}`)
				case "wall.getById":
					if r.FormValue("posts") != "-9_58" {
						t.Error("wall.getById requested the wrong post")
					}
					id := 42
					if tc.first == "wrong poll" && len(calls) == 4 {
						id = 43
					}
					fmt.Fprintf(w, `{"response":{"items":[{"id":58,"owner_id":-9,"attachments":[{"type":"poll","poll":{"id":%d,"owner_id":-9}}]}]}}`, id)
				default:
					t.Errorf("unexpected API method %s", method)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			source := domain.Post{ID: 20, TelegramMessageID: 122, VKGroupID: 9, Text: tc.text, MediaCount: len(media.items)}
			if !tc.noPoll {
				source.Poll = &domain.Poll{
					Question: "Чай?", Options: []string{"Да, пожалуйста", "Нет"}, Quiz: tc.quiz,
					Anonymous: tc.anonymous, AllowMultiple: tc.multiple, EndDate: tc.endDate, RevotingDisabled: tc.disableRevoting,
				}
			}
			run := func() error {
				service := &MigrationService{tgClient: &MockTGClient{}, vkClient: client,
					mediaRepo: media, postRepo: repository.NewPostRepository(db),
					commentRepo: publicationRepo(t, nil), cfg: &config.Config{RetryMaxAttempts: 1}, log: log}
				post := source
				post.VKPostID, post.VKPollAttachment = database.vkPostID, database.attachment
				err := service.migratePost(t.Context(), &post)
				if post.Text != source.Text {
					t.Fatalf("migration changed the original Telegram text: %q", post.Text)
				}
				return err
			}

			err := run()
			if tc.first != "" {
				if err == nil || database.completed {
					t.Fatalf("premature completion after %q: %v", tc.first, err)
				}
				switch tc.first {
				case "reject wall":
					if !errors.Is(err, api.ErrParam) || database.roundPostSQL.pending || database.attachment != attachment {
						t.Fatalf("definite rejection lost the poll or left a wall reservation: %v", err)
					}
				case "wrong revoting flag":
					if database.vkPostID != 0 || database.attachment != attachment || !strings.Contains(err.Error(), "different properties") {
						t.Fatalf("mismatched flag lost the receipt or allowed wall publication: %v", err)
					}
				case "wrong poll":
					if database.vkPostID != 58 || !strings.Contains(err.Error(), "did not confirm expected attachment") {
						t.Fatalf("wall verification did not preserve the returned post ID: %v", err)
					}
				}
				err = run()
			}

			mu.Lock()
			defer mu.Unlock()
			unknown := strings.HasPrefix(tc.first, "lose ")
			if (err != nil) != unknown || database.completed == unknown || !slices.Equal(calls, tc.want) {
				t.Fatalf("completed=%t, err=%v, requests=%v, want %v", database.completed, err, calls, tc.want)
			}
			if database.pollState.pending != (tc.first == "lose poll response") ||
				database.roundPostSQL.pending != (tc.first == "lose wall response") {
				t.Fatal("incorrect reservation after restart")
			}
			wantPosts := 1
			if tc.first == "lose poll response" {
				wantPosts = 0
			}
			if createdPosts != wantPosts {
				t.Fatalf("created %d wall posts, want %d", createdPosts, wantPosts)
			}
		})
	}
}
