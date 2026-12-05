package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

type linkEditConnector struct {
	driver.Connector
	conn *linkEditSQLConn
}

func (c linkEditConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }

type linkEditSQLConn struct {
	driver.Conn
	t       *testing.T
	locked  *bool
	payload []byte
	writes  func(string, []driver.NamedValue)
}

func (c *linkEditSQLConn) Close() error { return nil }

func (c *linkEditSQLConn) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Rows, error) {
	if !*c.locked || len(args) != 2 || args[0].Value != int64(2) || args[1].Value != int64(40) {
		c.t.Fatalf("reload outside lock or with wrong row: locked=%v args=%v", *c.locked, args)
	}
	return &linkEditSQLRow{payload: c.payload}, nil
}

func (c *linkEditSQLConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !*c.locked {
		c.t.Fatal("stored edit result outside lock")
	}
	if c.writes != nil {
		c.writes(query, args)
	}
	return driver.RowsAffected(1), nil
}

type linkEditSQLRow struct {
	read    bool
	payload []byte
}

func (*linkEditSQLRow) Columns() []string { return []string{"payload", "comment_id"} }
func (*linkEditSQLRow) Close() error      { return nil }
func (r *linkEditSQLRow) Next(values []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	values[1] = int64(0)
	if r.payload != nil {
		values[0] = r.payload
		return nil
	}
	values[0] = []byte(`{"OriginalText":"caption","SentText":"stale rendered caption","Attachments":["photo-9_7","video-9_8"]}`)
	return nil
}

func TestSyncLinkEditReloadsCommentPayloadUnderPostLock(t *testing.T) {
	locked := false
	db := sql.OpenDB(linkEditConnector{conn: &linkEditSQLConn{t: t, locked: &locked}})
	t.Cleanup(func() { _ = db.Close() })
	repo := &MockCommentRepository{}
	repo.LockPostFunc = func(_ context.Context, postID int64) (repository.CommentRepositoryInterface, func(), error) {
		if postID != 2 {
			t.Fatalf("lock post %d", postID)
		}
		locked = true
		return repo, func() { locked = false }, nil
	}
	edits := 0
	svc := &MigrationService{commentRepo: repo, postRepo: repository.NewPostRepository(db), vkClient: &MockVKClient{
		EditCommentFunc: func(_ context.Context, groupID, vkID int64, text string, attachments ...string) error {
			edits++
			if !locked || groupID != 9 || vkID != 40 || text != "caption" || !slices.Equal(attachments, []string{"photo-9_7", "video-9_8"}) {
				t.Fatalf("stale edit or incorrect lock: %v %d/%d %q %v", locked, groupID, vkID, text, attachments)
			}
			return nil
		},
	}}
	mapping := domain.ChannelMapping{TelegramChannelID: 1, VKGroupID: 9}
	pending := repository.PendingPostLinkEdit{ChannelMapping: mapping, PostID: 2, VKCommentID: 40,
		PostLinkEdit: domain.PostLinkEdit{OriginalText: "caption", SentText: "video link", Attachments: []string{"photo-9_7"}}}

	err := svc.syncLinkEdit(t.Context(), mapping, pending)

	if err != nil || edits != 1 || locked {
		t.Fatalf("sync returned %v, edits=%d, locked=%v", err, edits, locked)
	}
}
