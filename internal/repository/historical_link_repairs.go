package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/telegram-vk-migrator/internal/domain"
)

const historicalLinkRepairVersion = 1

type HistoricalLinkCandidate struct {
	PostID       int64
	CommentID    int64
	Text         string
	ReplyContext string
	ReplyTargets json.RawMessage
	Plan         json.RawMessage
}

// StartHistoricalLinkSweep фиксирует границу уже импортированных записей один раз для пары.
func (r *PostRepository) StartHistoricalLinkSweep(ctx context.Context, mapping domain.ChannelMapping) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO post_import_pairs (telegram_channel_id, vk_group_id, historical_link_post_cutoff, historical_link_comment_cutoff)
		SELECT $1, $2,
		       COALESCE((SELECT MAX(p.id) FROM posts p WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2), 0),
		       COALESCE((SELECT MAX(c.id) FROM comments c JOIN posts p ON p.id = c.post_id
		                 WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2), 0)
		WHERE NOT EXISTS (SELECT 1 FROM post_import_pairs
		                  WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND historical_link_post_cutoff IS NOT NULL)
		ON CONFLICT (telegram_channel_id, vk_group_id) DO UPDATE SET
		    historical_link_post_cutoff = EXCLUDED.historical_link_post_cutoff,
		    historical_link_comment_cutoff = EXCLUDED.historical_link_comment_cutoff
		WHERE post_import_pairs.historical_link_post_cutoff IS NULL`,
		mapping.TelegramChannelID, mapping.VKGroupID)

	return err
}

// NextHistoricalLinkCandidate выбирает только опубликованные записи с признаками внутренних ссылок.
func (r *PostRepository) NextHistoricalLinkCandidate(ctx context.Context, mapping domain.ChannelMapping, dryRun bool) (*HistoricalLinkCandidate, error) {
	var candidate HistoricalLinkCandidate
	var plan []byte
	err := r.db.QueryRowContext(ctx, `
		WITH published AS (
			SELECT p.id, p.vk_post_id, p.text, p.telegram_reply_targets, bounds.historical_link_comment_cutoff
			FROM posts p JOIN post_import_pairs bounds USING (telegram_channel_id, vk_group_id)
			WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.status = 'completed'
			  AND p.vk_post_id > 0 AND p.id <= bounds.historical_link_post_cutoff
		), candidates AS (
			SELECT p.vk_post_id, 0::bigint AS vk_comment_id, COALESCE(p.text, '') AS body,
			       '' AS reply_context, p.telegram_reply_targets AS reply_targets
			FROM published p
			WHERE p.text ~* '(t\.me/|telegram\.me/|tg://)' OR p.telegram_reply_targets <> '[]'::jsonb
			UNION ALL
			SELECT p.vk_post_id, COALESCE((c.vk_comment_ids->>0)::bigint, c.vk_comment_id),
			       c.text, c.telegram_reply_context, '[]'::jsonb
			FROM published p JOIN comments c ON c.post_id = p.id
			WHERE c.status = 'completed' AND c.id <= p.historical_link_comment_cutoff
			  AND COALESCE((c.vk_comment_ids->>0)::bigint, c.vk_comment_id) > 0
			  AND (c.text ~* '(t\.me/|telegram\.me/|tg://)' OR c.telegram_reply_context ~* '(t\.me/|telegram\.me/|tg://)')
		)
		SELECT c.vk_post_id, c.vk_comment_id, c.body, c.reply_context, c.reply_targets, r.plan
		FROM candidates c LEFT JOIN historical_link_repairs r ON r.version = $3
		     AND r.telegram_channel_id = $1 AND r.vk_group_id = $2
		     AND r.vk_post_id = c.vk_post_id AND r.vk_comment_id = c.vk_comment_id
		WHERE c.vk_comment_id >= 0 AND (r.state IS NULL OR (r.state = 'waiting' AND r.next_attempt_at <= NOW())
		    OR (r.state = 'previewed' AND NOT $4))
		ORDER BY r.next_attempt_at NULLS FIRST, c.vk_post_id, c.vk_comment_id
		LIMIT 1`, mapping.TelegramChannelID, mapping.VKGroupID, historicalLinkRepairVersion, dryRun).
		Scan(&candidate.PostID, &candidate.CommentID, &candidate.Text, &candidate.ReplyContext, &candidate.ReplyTargets, &plan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	candidate.Plan = plan

	return &candidate, err
}

// SaveHistoricalLinkRepair хранит план до правки и завершённые результаты между запусками.
func (r *PostRepository) SaveHistoricalLinkRepair(ctx context.Context, mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate, state string) error {
	var plan any
	if len(candidate.Plan) > 0 {
		plan = string(candidate.Plan)
	}

	_, err := r.db.ExecContext(ctx, `
		INSERT INTO historical_link_repairs (version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id, state, plan, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, NOW() + INTERVAL '5 minutes')
		ON CONFLICT (version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id)
		DO UPDATE SET state = EXCLUDED.state, plan = EXCLUDED.plan, next_attempt_at = EXCLUDED.next_attempt_at
		WHERE historical_link_repairs.state IN ('waiting', 'previewed')`, historicalLinkRepairVersion, mapping.TelegramChannelID,
		mapping.VKGroupID, candidate.PostID, candidate.CommentID, state, plan)

	return err
}
