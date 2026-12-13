package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/telegram-vk-migrator/internal/domain"
)

const (
	historicalLinkRepairVersion       = 1
	historicalHeaderRepairVersion     = 2
	historicalAuthorRepairVersion     = 3
	historicalPublicLinkRepairVersion = 4
	historicalPlainAuthorVersion      = 5
	historicalPlainRecipientVersion   = 6
)

type HistoricalLinkCandidate struct {
	Version      int
	PostID       int64
	CommentID    int64
	Text         string
	Header       string
	ReplyContext string
	ReplyTargets json.RawMessage
	Plan         json.RawMessage
	ExternalOnly bool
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

// NextHistoricalLinkCandidate выбирает опубликованные записи с внутренними ссылками или старыми служебными подписями.
func (r *PostRepository) NextHistoricalLinkCandidate(ctx context.Context, mapping domain.ChannelMapping, dryRun bool) (*HistoricalLinkCandidate, error) {
	var candidate HistoricalLinkCandidate
	var plan []byte
	err := r.db.QueryRowContext(ctx, `
		WITH published AS (
			SELECT p.id, p.vk_post_id, p.text, p.telegram_reply_targets,
			       bounds.historical_link_post_cutoff, bounds.historical_link_comment_cutoff
			FROM posts p JOIN post_import_pairs bounds USING (telegram_channel_id, vk_group_id)
			WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.status = 'completed' AND p.vk_post_id > 0
		), candidates AS (
			SELECT p.vk_post_id, 0::bigint AS vk_comment_id, COALESCE(p.text, '') AS body,
			       '' AS header, '' AS reply_context, p.telegram_reply_targets AS reply_targets, false AS legacy_header, false AS double_id,
			       COALESCE(p.text, '') ~* '(t\.me/|telegram\.me/)' AS public_links,
			       p.id > p.historical_link_post_cutoff AS external_only, false AS author_mention, false AS recipient_mention
			FROM published p
			WHERE p.text ~* '(t\.me/|telegram\.me/)'
			   OR (p.id <= p.historical_link_post_cutoff AND (p.text ~* 'tg://' OR p.telegram_reply_targets <> '[]'::jsonb))
			UNION ALL
			SELECT p.vk_post_id, part.id,
			       CASE WHEN part.num = 1 THEN c.text ELSE '' END,
			       CASE WHEN legacy.header OR legacy.double_id OR legacy.author_mention OR legacy.recipient_mention THEN c.telegram_header ELSE '' END,
			       CASE WHEN part.num = 1 THEN c.telegram_reply_context ELSE '' END,
			       '[]'::jsonb, legacy.header, legacy.double_id,
			       part.num = 1 AND (COALESCE(c.text, '') ~* '(t\.me/|telegram\.me/)'
			                      OR COALESCE(c.telegram_reply_context, '') ~* '(t\.me/|telegram\.me/)'),
			       p.id > p.historical_link_post_cutoff OR c.id > p.historical_link_comment_cutoff, legacy.author_mention, legacy.recipient_mention
			FROM published p JOIN comments c ON c.post_id = p.id
			CROSS JOIN LATERAL (
			    SELECT c.telegram_header ~ '(^Пользователь Telegram( → |$)|→ (Пользователь|Канал) Telegram$)' AS header,
			           c.telegram_header ~ ' \(@id[0-9]+(\) \(@[A-Za-z0-9_]+\)| \(@[A-Za-z0-9_]+\)\))( → |$)' AS double_id,
			           NOT starts_with(c.telegram_header, '→ ') AND
			           split_part(c.telegram_header, ' → ', 1) ~ ' \(@[A-Za-z0-9_]+\)\)?$' AS author_mention,
			           split_part(c.telegram_header, '→ ', 2) ~ ' \(@[A-Za-z0-9_]+\)\)?$' AS recipient_mention
			) legacy
			CROSS JOIN LATERAL jsonb_array_elements_text(
			    CASE WHEN c.vk_comment_ids <> '[]'::jsonb THEN c.vk_comment_ids
			         ELSE jsonb_build_array(c.vk_comment_id) END
			) WITH ORDINALITY AS ids(value, num)
			CROSS JOIN LATERAL (SELECT ids.value::bigint AS id, ids.num) part
			WHERE c.status = 'completed' AND NOT c.vk_publication_pending AND part.id > 0
			  AND (legacy.header OR legacy.double_id OR legacy.author_mention OR legacy.recipient_mention OR (part.num = 1 AND (
			       c.text ~* '(t\.me/|telegram\.me/)' OR c.telegram_reply_context ~* '(t\.me/|telegram\.me/)'
			       OR (p.id <= p.historical_link_post_cutoff AND c.id <= p.historical_link_comment_cutoff
			           AND (c.text ~* 'tg://' OR c.telegram_reply_context ~* 'tg://')))))
		), versioned AS (
			SELECT c.*, COALESCE(old.version, CASE WHEN c.recipient_mention THEN $9::integer WHEN c.author_mention THEN $8::integer WHEN c.public_links THEN $7::integer WHEN c.double_id THEN $6::integer
			       WHEN c.legacy_header THEN $5::integer ELSE $3::integer END) AS version
			FROM candidates c LEFT JOIN LATERAL (
			    SELECT r.version FROM historical_link_repairs r
			    WHERE r.version IN ($3, $5, $6, $7, $8, $9)
			      AND r.telegram_channel_id = $1 AND r.vk_group_id = $2
			      AND r.vk_post_id = c.vk_post_id AND r.vk_comment_id = c.vk_comment_id
			      AND (r.state = 'conflict' OR (r.plan IS NOT NULL AND r.state = 'waiting'))
			    ORDER BY r.version LIMIT 1
			) old ON true
			WHERE NOT EXISTS (
			    SELECT 1 FROM historical_link_repairs q
			    WHERE q.telegram_channel_id = $1 AND q.vk_group_id = $2
			      AND q.vk_post_id = c.vk_post_id AND q.vk_comment_id = c.vk_comment_id AND q.state = 'quarantined'
			)
		)
		SELECT c.version, c.vk_post_id, c.vk_comment_id, c.body, c.header, c.reply_context, c.reply_targets, r.plan, c.external_only
		FROM versioned c LEFT JOIN historical_link_repairs r ON r.version = c.version
		     AND r.telegram_channel_id = $1 AND r.vk_group_id = $2
		     AND r.vk_post_id = c.vk_post_id AND r.vk_comment_id = c.vk_comment_id
		WHERE r.state IS NULL OR (r.state = 'waiting' AND r.next_attempt_at <= NOW())
		    OR (r.state = 'previewed' AND NOT $4)
		ORDER BY c.vk_comment_id DESC, r.next_attempt_at NULLS FIRST, c.vk_post_id
		LIMIT 1`, mapping.TelegramChannelID, mapping.VKGroupID, historicalLinkRepairVersion, dryRun, historicalHeaderRepairVersion, historicalAuthorRepairVersion, historicalPublicLinkRepairVersion, historicalPlainAuthorVersion, historicalPlainRecipientVersion).
		Scan(&candidate.Version, &candidate.PostID, &candidate.CommentID, &candidate.Text, &candidate.Header, &candidate.ReplyContext, &candidate.ReplyTargets, &plan, &candidate.ExternalOnly)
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
		WHERE historical_link_repairs.state IN ('waiting', 'previewed')`, candidate.Version, mapping.TelegramChannelID,
		mapping.VKGroupID, candidate.PostID, candidate.CommentID, state, plan)

	return err
}

// ConfirmHistoricalEdit удерживает исходный план до проверки результата в VK.
// После сбоя между COMMIT и очисткой журнала разрешена только сверка уже завершённой операции.
func (r *PostRepository) ConfirmHistoricalEdit(ctx context.Context, mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate,
	hold bool, verify func(done bool) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	args := historicalPlanArgs(mapping, candidate)
	var state string
	if err := tx.QueryRowContext(ctx, "SELECT state FROM historical_link_repairs WHERE "+historicalPlanMatch+" FOR UPDATE", args...).Scan(&state); err != nil ||
		(state != "waiting" && state != "quarantined" && state != "done") {
		return errors.New("historical VK plan or state changed")
	}

	if err := verify(state == "done"); err != nil {
		return err
	}

	if hold {
		return nil
	}

	if state != "done" {
		result, err := tx.ExecContext(ctx, "UPDATE historical_link_repairs SET state = 'done' WHERE "+historicalPlanMatch+" AND state IN ('waiting', 'quarantined')", args...)
		if err != nil {
			return err
		}

		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.New("historical VK edit was not recorded")
		}
	}

	return tx.Commit()
}

const historicalPlanMatch = `version = $1 AND telegram_channel_id = $2 AND vk_group_id = $3
		AND vk_post_id = $4 AND vk_comment_id = $5 AND plan = $6::jsonb`

func historicalPlanArgs(mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate) []any {
	return []any{candidate.Version, mapping.TelegramChannelID, mapping.VKGroupID, candidate.PostID, candidate.CommentID, string(candidate.Plan)}
}

// Карантин сохраняет исходный план и срок повтора. Повтор команды после сбоя безопасен.
func (r *PostRepository) QuarantineHistoricalEdit(ctx context.Context, mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate,
	save func() error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("cannot start historical quarantine")
	}
	defer tx.Rollback()

	query := "SELECT state FROM historical_link_repairs WHERE " + historicalPlanMatch
	if save != nil {
		query = "UPDATE historical_link_repairs SET state = 'quarantined' WHERE " + historicalPlanMatch +
			" AND state IN ('waiting', 'quarantined') RETURNING state"
	}

	var state string
	if err := tx.QueryRowContext(ctx, query, historicalPlanArgs(mapping, candidate)...).Scan(&state); err != nil || state != "quarantined" {
		return errors.New("cannot verify quarantined historical plan and state")
	}

	if save == nil {
		return nil
	}

	if err := save(); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return errors.New("quarantine commit uncertain; repeat quarantine before release")
	}

	return nil
}

// HistoricalConflictPlan возвращает только конфликт с сохранённым планом исходной пары.
func (r *PostRepository) HistoricalConflictPlan(ctx context.Context, mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate) error {
	var plan []byte
	err := r.db.QueryRowContext(ctx, `
		SELECT plan FROM historical_link_repairs WHERE version=$1 AND telegram_channel_id=$2 AND vk_group_id=$3
			AND vk_post_id=$4 AND vk_comment_id=$5 AND state='conflict' AND plan IS NOT NULL`,
		candidate.Version, mapping.TelegramChannelID, mapping.VKGroupID, candidate.PostID, candidate.CommentID).Scan(&plan)
	if err != nil {
		return err
	}

	candidate.Plan = plan

	return nil
}

// SingleCommentReceipt исключает неоднозначные записи, составные комментарии и незавершённое восстановление.
func (r *PostRepository) SingleCommentReceipt(ctx context.Context, postID, commentID int64, reply int) (int64, string, error) {
	var id int64
	var ref string
	err := r.db.QueryRowContext(ctx, `
		SELECT c.id, c.vk_attachment FROM comments c
		WHERE c.post_id=$1 AND c.status='completed' AND NOT c.vk_publication_pending AND c.vk_repair_attachment=''
		  AND c.vk_comment_id=$2 AND (COALESCE(c.vk_comment_ids,'[]'::jsonb) IN ('[]'::jsonb,jsonb_build_array($2::bigint)))
		  AND NOT (c.vk_media_uploads ? 'excluded_photo')
		  AND COALESCE((SELECT COALESCE((par.vk_comment_ids->>-1)::bigint,par.vk_comment_id)
		    FROM comments par WHERE par.post_id=c.post_id AND par.status='completed' AND c.telegram_reply_to_id>0
		      AND (par.telegram_message_id=c.telegram_reply_to_id OR par.telegram_album_ids @> jsonb_build_array(c.telegram_reply_to_id))),0)=$3
		  AND NOT EXISTS (SELECT 1 FROM comments other WHERE other.post_id=c.post_id AND other.id<>c.id
		    AND (other.vk_comment_id=$2 OR other.vk_comment_ids @> jsonb_build_array($2::bigint)))`, postID, commentID, reply).Scan(&id, &ref)

	return id, ref, err
}

// ApproveHistoricalConflict сохраняет старый план внутри нового и не меняет срок следующей попытки.
func (r *PostRepository) ApproveHistoricalConflict(ctx context.Context, mapping domain.ChannelMapping, candidate *HistoricalLinkCandidate, plan []byte, changed bool) error {
	state := "waiting"
	if !changed {
		state = "done"
	}

	args := append(historicalPlanArgs(mapping, candidate), string(plan), state)
	result, err := r.db.ExecContext(ctx, "UPDATE historical_link_repairs SET state=$8, plan=$7::jsonb WHERE "+
		historicalPlanMatch+" AND state='conflict'", args...)
	if err != nil {
		return err
	}

	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("historical conflict or plan changed")
	}

	return nil
}
