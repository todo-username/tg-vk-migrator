#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if ! docker compose version >/dev/null 2>&1; then
    echo "Установите Docker Engine с плагином Docker Compose." >&2
    exit 1
fi

if [[ ! -f .env ]]; then
    (umask 077; cp .env.example .env)
    echo "Заполните .env и создайте каталог FFMPEG_HOST_TEMP_DIR. Шаги описаны в QUICKSTART.md."
    exit 0
fi

docker compose config --quiet
mkdir -p session
docker compose build migrator
docker compose run --rm --no-deps migrator sh -ec '
    if [ ! -s "$TELEGRAM_SESSION_FILE" ]; then
        ./create_session
    fi
    if [ ! -s "$VK_TOKEN_FILE" ] && [ -z "$VK_ACCESS_TOKEN" ]; then
        ./vk_auth
    fi
'
docker compose up -d --wait
docker compose ps
