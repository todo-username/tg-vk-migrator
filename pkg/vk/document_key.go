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

// DocumentAccessKey получает ключ сохранённого документа по владельцу и ID без суффикса.
func (c *Client) DocumentAccessKey(ctx context.Context, id string) (string, error) {
	if !documentID.MatchString(id) {
		return "", fmt.Errorf("invalid VK document ID")
	}

	docs, err := c.api.DocsGetByID(api.Params{"docs": id}.WithContext(ctx))
	if err != nil {
		c.log.Warn("Could not check saved VK document", "document_id", id)

		return "", fmt.Errorf("read saved VK document %s: %w", id, err)
	}

	for _, doc := range docs {
		if fmt.Sprintf("%d_%d", doc.OwnerID, doc.ID) != id {
			continue
		}

		isGIF := strings.EqualFold(doc.Ext, "gif")
		c.log.Info("Checked saved VK document", "document_id", id, "found", true, "is_gif", isGIF, "has_access_key", doc.AccessKey != "")
		if !isGIF {
			return "", fmt.Errorf("VK did not confirm GIF format for saved document %s", id)
		}

		if doc.AccessKey != "" && !documentAccessKey.MatchString(doc.AccessKey) {
			return "", fmt.Errorf("invalid access key for saved VK document %s", id)
		}

		return doc.AccessKey, nil
	}

	c.log.Info("Checked saved VK document", "document_id", id, "found", false)

	return "", fmt.Errorf("VK did not return saved document %s", id)
}
