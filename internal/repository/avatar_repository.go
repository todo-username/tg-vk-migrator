package repository

import (
	"context"
	"database/sql"
)

type AvatarRepository struct {
	db *sql.DB
}

func NewAvatarRepository(db *sql.DB) *AvatarRepository {
	return &AvatarRepository{db: db}
}

func (r *AvatarRepository) IsCurrent(ctx context.Context, kind string, targetID, sourceID, photoID int64) (bool, error) {
	var current bool
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM avatars
		WHERE target_kind = $1 AND target_id = $2 AND source_id = $3 AND source_photo_id = $4)
	`, kind, targetID, sourceID, photoID).Scan(&current)
	return current, err
}

func (r *AvatarRepository) Save(ctx context.Context, kind string, targetID, sourceID, photoID int64) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO avatars (target_kind, target_id, source_id, source_photo_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (target_kind, target_id) DO UPDATE
		SET source_id = EXCLUDED.source_id, source_photo_id = EXCLUDED.source_photo_id
	`, kind, targetID, sourceID, photoID)
	return err
}
