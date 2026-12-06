#!/usr/bin/env bash
set -euo pipefail
umask 077

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

backup_dir="backups/backup_$(date +%Y%m%d_%H%M%S)"
mkdir -p backups
mkdir "$backup_dir"
docker compose exec -T postgres sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB"' > "$backup_dir/database.sql"
if [[ -f .env ]]; then
    cp .env "$backup_dir/.env"
fi

echo "Резервная копия сохранена в $backup_dir."
docker compose up -d --build --wait migrator
docker compose ps
