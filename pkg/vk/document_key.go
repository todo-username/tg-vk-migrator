package vk

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

var (
	documentID        = regexp.MustCompile(`^-?[0-9]+_[1-9][0-9]*$`)
	documentAccessKey = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

// DocumentAccessKey reads the key of a saved document using its bare owner/ID.
func (c *Client) DocumentAccessKey(ctx context.Context, id string) (string, error) {
	if !documentID.MatchString(id) {
		return "", fmt.Errorf("invalid VK document ID")
	}
	docs, err := c.api.DocsGetByID(api.Params{"docs": id}.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("read saved VK document %s: %w", id, err)
	}
	for _, doc := range docs {
		if fmt.Sprintf("%d_%d", doc.OwnerID, doc.ID) != id {
			continue
		}
		if doc.Ext != "" && !strings.EqualFold(doc.Ext, "gif") {
			return "", fmt.Errorf("saved VK document %s is not a GIF", id)
		}
		if doc.AccessKey != "" && !documentAccessKey.MatchString(doc.AccessKey) {
			return "", fmt.Errorf("invalid access key for saved VK document %s", id)
		}
		return doc.AccessKey, nil
	}
	return "", fmt.Errorf("VK did not return saved document %s", id)
}
