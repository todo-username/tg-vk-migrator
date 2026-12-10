package vk

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

func pollAttachmentID(groupID int64, attachment string) (int64, error) {
	id, ok := strings.CutPrefix(attachment, fmt.Sprintf("poll%d_", -groupID))
	pollID, err := strconv.ParseInt(id, 10, 64)
	if groupID <= 0 || !ok || err != nil || pollID <= 0 || id != strconv.FormatInt(pollID, 10) {
		return 0, fmt.Errorf("missing or invalid saved VK poll attachment for community %d", groupID)
	}

	return pollID, nil
}

func (c *Client) CheckPoll(ctx context.Context, groupID int64, attachment, question string, options []string, multiple, anonymous, disableRevoting bool, endDate int64) error {
	pollID, err := pollAttachmentID(groupID, attachment)
	if err != nil {
		return err
	}

	poll, err := c.readWallPoll(ctx, groupID, pollID)
	if err != nil {
		return err
	}

	if poll.Question != question || bool(poll.Multiple) != multiple || bool(poll.Anonymous) != anonymous ||
		bool(poll.DisableUnvote) != disableRevoting || int64(poll.EndDate) != endDate || len(poll.Answers) != len(options) {
		return fmt.Errorf("VK poll %s has different properties from the Telegram poll", attachment)
	}

	for i, answer := range poll.Answers {
		if answer.Text != options[i] {
			return fmt.Errorf("VK poll %s has a different answer at position %d", attachment, i+1)
		}
	}

	return nil
}

func (c *Client) readWallPoll(ctx context.Context, groupID, pollID int64) (api.PollsGetByIDResponse, error) {
	poll, err := c.api.PollsGetByID(api.Params{
		"owner_id": -groupID, "poll_id": pollID, "is_board": false,
	}.WithContext(ctx))
	if err != nil {
		return poll, fmt.Errorf("polls.getById owner_id=%d poll_id=%d v=%s: %w", -groupID, pollID, c.api.Version, err)
	}

	c.log.Info("Read VK poll", "owner_id", poll.OwnerID, "poll_id", poll.ID,
		"closed", poll.Closed, "is_board", poll.IsBoard, "end_date", poll.EndDate,
		"anonymous", poll.Anonymous, "multiple", poll.Multiple, "answer_count", len(poll.Answers))

	if int64(poll.OwnerID) != -groupID || int64(poll.ID) != pollID || bool(poll.IsBoard) {
		return poll, fmt.Errorf("polls.getById did not confirm wall poll %d_%d", -groupID, pollID)
	}

	return poll, nil
}

func (c *Client) VerifyWallPoll(ctx context.Context, groupID, postID int64, attachment string) error {
	pollID, err := pollAttachmentID(groupID, attachment)
	if err != nil {
		return err
	}

	ref := fmt.Sprintf("%d_%d", -groupID, postID)
	response, err := c.api.WallGetByID(api.Params{"posts": ref}.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("wall.getById %s: %w", ref, err)
	}

	for _, post := range response.Items {
		if int64(post.OwnerID) != -groupID || int64(post.ID) != postID || bool(post.IsDeleted) {
			continue
		}

		for _, item := range post.Attachments {
			if item.Type == "poll" && int64(item.Poll.OwnerID) == -groupID && int64(item.Poll.ID) == pollID {
				return nil
			}
		}
	}

	return fmt.Errorf("VK wall post %s did not confirm expected attachment %s", ref, attachment)
}
