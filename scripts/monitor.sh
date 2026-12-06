#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

docker compose ps
docker compose exec -T postgres sh -c 'exec psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" "$@"' sh \
    -c 'SELECT status, count(*) FROM posts GROUP BY status ORDER BY status;' \
    -c 'SELECT status, count(*) FROM media GROUP BY status ORDER BY status;' \
    -c 'SELECT status, count(*) FROM comments GROUP BY status ORDER BY status;' \
    -c "SELECT telegram_channel_id, telegram_message_id, retry_count, error_message
        FROM posts WHERE status = 'failed' ORDER BY created_at LIMIT 5;" \
    -c "SELECT pg_size_pretty(pg_database_size(current_database())) AS database_size;"
