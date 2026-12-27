package repository

import (
	"database/sql"
	"fmt"
)

func RunMigrations(db *sql.DB) error {
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS posts (
			id BIGSERIAL PRIMARY KEY,
			telegram_channel_id BIGINT NOT NULL,
			telegram_message_id INTEGER NOT NULL,
			vk_group_id BIGINT NOT NULL,
			vk_post_id BIGINT,
			text TEXT,
			media_type VARCHAR(50),
			media_count INTEGER DEFAULT 0,
			has_poll BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL,
			migrated_at TIMESTAMP,
			status VARCHAR(20) NOT NULL DEFAULT 'pending',
			error_message TEXT,
			retry_count INTEGER DEFAULT 0
		)`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS telegram_reply_targets JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS telegram_preview_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS telegram_channel_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS telegram_message_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_group_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_post_id BIGINT`,
		// Старые записи сохраняют прежний ключ операции. Только новые получают UUID.
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_publication_guid UUID`,
		`ALTER TABLE posts ALTER COLUMN vk_publication_guid SET DEFAULT gen_random_uuid()`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS text TEXT`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS media_type VARCHAR(50)`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS media_count INTEGER DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS has_poll BOOLEAN DEFAULT FALSE`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS migrated_at TIMESTAMP`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS status VARCHAR(20) NOT NULL DEFAULT 'pending'`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS error_message TEXT`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS retry_count INTEGER DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS grouped_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS carousel BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_poll_attachment TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_poll_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS poll_data TEXT`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS comments_checked_at TIMESTAMPTZ`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS comments_read_at TIMESTAMPTZ`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS comments_reply_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS comments_last_reply_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS comments_replies_checked BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS id BIGSERIAL`,
		`DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'posts'::regclass AND contype = 'p') THEN
				ALTER TABLE posts ADD CONSTRAINT posts_pkey PRIMARY KEY (id);
			END IF;
		END $$`,
		// Строки с нулевыми ID остались от старой схемы и не соответствуют ни одному посту.
		`DELETE FROM posts WHERE telegram_channel_id = 0 OR telegram_message_id = 0`,
		`DROP INDEX IF EXISTS unique_posts_channel_msg`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_posts_channel_group_msg ON posts(telegram_channel_id, vk_group_id, telegram_message_id)`,
		`ALTER TABLE posts DROP CONSTRAINT IF EXISTS posts_telegram_channel_id_telegram_message_id_key`,
		`DROP INDEX IF EXISTS uq_posts_channel_msg`,
		`CREATE INDEX IF NOT EXISTS idx_posts_status ON posts(status)`,
		`CREATE INDEX IF NOT EXISTS idx_posts_channel ON posts(telegram_channel_id)`,
		`CREATE INDEX IF NOT EXISTS idx_posts_created_at ON posts(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_posts_pair_comment_checks ON posts (telegram_channel_id, vk_group_id, comments_checked_at ASC NULLS FIRST, id DESC)
			WHERE status = 'completed' AND vk_post_id > 0`,

		`CREATE TABLE IF NOT EXISTS media (
			id BIGSERIAL PRIMARY KEY,
			post_id BIGINT NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
			telegram_file_id VARCHAR(255) NOT NULL,
			telegram_file_type VARCHAR(50) NOT NULL,
			vk_attachment_type VARCHAR(50),
			vk_attachment_id VARCHAR(255),
			uploaded_at TIMESTAMP,
			status VARCHAR(20) NOT NULL DEFAULT 'pending',
			error_message TEXT,
			retry_count INTEGER DEFAULT 0
		)`,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS telegram_message_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS vk_upload_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		wallVideoPlaybackConfirmationMigration,
		mediaExclusionMigration,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS telegram_media_index INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS id BIGSERIAL`,
		`DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'media'::regclass AND contype = 'p') THEN
				ALTER TABLE media ADD CONSTRAINT media_pkey PRIMARY KEY (id);
			END IF;
		END $$`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_media_post_file ON media(post_id, telegram_file_id)`,
		`ALTER TABLE media DROP CONSTRAINT IF EXISTS media_telegram_file_id_key`,
		`CREATE INDEX IF NOT EXISTS idx_media_post_id ON media(post_id)`,
		`CREATE INDEX IF NOT EXISTS idx_media_status ON media(status)`,

		`CREATE TABLE IF NOT EXISTS comments (
			id BIGSERIAL PRIMARY KEY,
			post_id BIGINT NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
			telegram_message_id INTEGER NOT NULL,
			vk_comment_id BIGINT,
			text TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL,
			migrated_at TIMESTAMP,
			status VARCHAR(20) NOT NULL DEFAULT 'pending',
			error_message TEXT,
			retry_count INTEGER DEFAULT 0,
			UNIQUE(post_id, telegram_message_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_comments_post_id ON comments(post_id)`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_photo_thread_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_media_uploads JSONB NOT NULL DEFAULT '{}'`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_media_thread_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_reply_to_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_header TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_reply_context TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_audio_only BOOLEAN`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_album_ids JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_attachment TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_comment_ids JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS id BIGSERIAL`,
		`DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'comments'::regclass AND contype = 'p') THEN
				ALTER TABLE comments ADD CONSTRAINT comments_pkey PRIMARY KEY (id);
			END IF;
		END $$`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_publication_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_publication_guid UUID`,
		`ALTER TABLE comments ALTER COLUMN vk_publication_guid SET DEFAULT gen_random_uuid()`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_repair_attachment TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS vk_video_recovery_checked BOOLEAN NOT NULL DEFAULT FALSE`,
		`CREATE INDEX IF NOT EXISTS idx_comments_status ON comments(status)`,
		`DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'posts'::regclass
				AND attname = 'created_at' AND atttypid = 'timestamp without time zone'::regtype) THEN
				ALTER TABLE posts ALTER COLUMN created_at TYPE TIMESTAMPTZ USING created_at AT TIME ZONE 'UTC';
			END IF;
			IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'comments'::regclass
				AND attname = 'created_at' AND atttypid = 'timestamp without time zone'::regtype) THEN
				ALTER TABLE comments ALTER COLUMN created_at TYPE TIMESTAMPTZ USING created_at AT TIME ZONE 'UTC';
			END IF;
		END $$`,
		`CREATE INDEX IF NOT EXISTS idx_posts_pair_created ON posts(telegram_channel_id, vk_group_id, created_at, telegram_message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_comments_post_created ON comments(post_id, created_at, telegram_message_id)`,

		`CREATE TABLE IF NOT EXISTS post_import_pairs (
			telegram_channel_id BIGINT NOT NULL,
			vk_group_id BIGINT NOT NULL,
			PRIMARY KEY (telegram_channel_id, vk_group_id)
		)`,
		`ALTER TABLE post_import_pairs ADD COLUMN IF NOT EXISTS text_format_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE post_import_pairs ADD COLUMN IF NOT EXISTS historical_link_post_cutoff BIGINT`,
		`ALTER TABLE post_import_pairs ADD COLUMN IF NOT EXISTS historical_link_comment_cutoff BIGINT`,
		`CREATE TABLE IF NOT EXISTS post_link_edits (
			post_id BIGINT NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
			vk_comment_id BIGINT NOT NULL,
			payload JSONB NOT NULL,
			next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (post_id, vk_comment_id)
		)`,
		`CREATE TABLE IF NOT EXISTS historical_link_repairs (
			version INTEGER NOT NULL,
			telegram_channel_id BIGINT NOT NULL,
			vk_group_id BIGINT NOT NULL,
			vk_post_id BIGINT NOT NULL,
			vk_comment_id BIGINT NOT NULL,
			state TEXT NOT NULL,
			plan JSONB,
			next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (version, telegram_channel_id, vk_group_id, vk_post_id, vk_comment_id)
		)`,
		`CREATE TABLE IF NOT EXISTS stories (
			telegram_channel_id BIGINT NOT NULL,
			vk_group_id BIGINT NOT NULL,
			telegram_story_id INTEGER NOT NULL,
			vk_story_id BIGINT,
			upload_result TEXT NOT NULL DEFAULT '',
			next_attempt_at TIMESTAMPTZ NOT NULL,
			PRIMARY KEY (telegram_channel_id, vk_group_id, telegram_story_id)
		)`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS vk_publication_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE comments ADD COLUMN IF NOT EXISTS telegram_sender_channel_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE stories ADD COLUMN IF NOT EXISTS vk_publication_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE stories ADD COLUMN IF NOT EXISTS vk_upload_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`CREATE TABLE IF NOT EXISTS avatars (
			target_kind TEXT NOT NULL,
			target_id BIGINT NOT NULL,
			source_id BIGINT NOT NULL,
			source_photo_id BIGINT NOT NULL,
			PRIMARY KEY (target_kind, target_id)
		)`,
		`ALTER TABLE avatars ADD COLUMN IF NOT EXISTS vk_upload_pending BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS vk_video_reservation TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS comment_auto_wall (
			comment_id BIGINT NOT NULL REFERENCES comments(id) ON DELETE CASCADE,
			video TEXT NOT NULL,
			reserved_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
			wall_id BIGINT NOT NULL DEFAULT 0,
			state TEXT NOT NULL DEFAULT 'watching',
			snapshot TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (comment_id, video)
		)`,
		`CREATE TABLE IF NOT EXISTS media_auto_wall (
			media_id BIGINT NOT NULL REFERENCES media(id) ON DELETE CASCADE,
			video TEXT NOT NULL,
			reserved_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
			wall_id BIGINT NOT NULL DEFAULT 0,
			state TEXT NOT NULL DEFAULT 'watching',
			snapshot TEXT NOT NULL DEFAULT '',
			manual BOOLEAN NOT NULL DEFAULT FALSE,
			PRIMARY KEY (media_id, video)
		)`,
		`DO $$
		BEGIN
			LOCK TABLE posts IN ACCESS EXCLUSIVE MODE;
			IF NOT EXISTS (
				SELECT 1 FROM pg_attribute WHERE attrelid = 'posts'::regclass
				  AND attname = 'comment_mode' AND NOT attisdropped
			) THEN
				ALTER TABLE posts ADD COLUMN comment_mode TEXT
					CHECK (comment_mode IN ('none', 'discussion', 'all'));
				UPDATE posts p SET comment_mode = 'all'
				WHERE p.comment_mode IS NULL AND (
					p.status <> 'pending' OR COALESCE(p.vk_post_id, 0) <> 0 OR p.vk_publication_pending
					OR COALESCE(p.retry_count, 0) <> 0 OR p.retry_after IS NOT NULL OR p.migrated_at IS NOT NULL
					OR p.error_message IS NOT NULL OR p.vk_poll_pending OR p.vk_poll_attachment <> ''
					OR p.comments_checked_at IS NOT NULL OR p.comments_read_at IS NOT NULL OR p.comments_replies_checked
					OR EXISTS (SELECT 1 FROM post_link_edits e WHERE e.post_id = p.id)
					OR EXISTS (SELECT 1 FROM comments c WHERE c.post_id = p.id)
					OR EXISTS (SELECT 1 FROM media m WHERE m.post_id = p.id AND (
						m.status <> 'pending' OR m.vk_upload_pending OR m.uploaded_at IS NOT NULL
						OR COALESCE(m.vk_attachment_id, '') <> '' OR COALESCE(m.retry_count, 0) <> 0
						OR m.error_message IS NOT NULL
						OR EXISTS (SELECT 1 FROM media_auto_wall w WHERE w.media_id = m.id)))
				);
			END IF;
		END $$`,
	}

	for i, migration := range migrations {
		if _, err := db.Exec(migration); err != nil {
			return fmt.Errorf("migration %d failed: %w", i, err)
		}
	}

	return nil
}
