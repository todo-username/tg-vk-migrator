#!/usr/bin/env bash
set -euo pipefail
umask 077

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

echo "Контейнеры и том PostgreSQL будут удалены. Исходники, .env и session/ сохранятся."
read -r -p "Введите yes для подтверждения: " confirmation
if [[ $confirmation != yes ]]; then
    exit 0
fi

read -r -p "Создать резервную копию PostgreSQL перед удалением? [y/N] " backup
if [[ $backup == [Yy] ]]; then
    backup_dir="backups/backup_$(date +%Y%m%d_%H%M%S)"
    mkdir -p backups
    mkdir "$backup_dir"
    docker compose exec -T postgres pg_dump -U migrator migrator > "$backup_dir/database.sql"
    echo "Резервная копия сохранена в $backup_dir."
fi

docker compose down -v
