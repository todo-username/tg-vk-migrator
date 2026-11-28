# Команды мигратора

Все Docker-команды выполняются из корня проекта. Для авторизации и списка
переменных см. [README](../README.md).

## Контейнеры

```bash
docker compose config --quiet
docker compose up -d --wait
docker compose ps
docker compose logs -f --tail=100 migrator
docker compose up -d --build migrator
docker compose restart migrator
docker compose stop migrator
```

`restart` запускает тот же контейнер. Для нового кода используйте `up --build`,
для изменений только в `.env` или Compose — `up -d migrator`.
Обычное обновление сохраняет PostgreSQL и каталог `session/`. Миграции
схемы выполняются при запуске приложения.

## Повторный перенос

```bash
docker compose exec -T migrator ./migrator backfill-comments -1001234567890 42
docker compose exec -T migrator ./migrator migrate-story -1001234567890 3
```

Замените ID канала и объекта на свои. Для альбома в `backfill-comments`
укажите ID первого сообщения. Точечный перенос сторис требует активной
публичной сторис с разрешённой пересылкой. `backfill-comments` также может
редактировать уже перенесённые вложения. Подробнее в [README](../README.md#порядок-постов-и-комментариев).

## PostgreSQL

```bash
docker compose exec postgres psql -U migrator -d migrator
```

```sql
SELECT status, count(*) FROM posts GROUP BY status;
SELECT status, count(*) FROM comments GROUP BY status;
SELECT status, count(*) FROM media GROUP BY status;

SELECT telegram_channel_id, telegram_message_id, created_at, retry_after, error_message
FROM posts
WHERE status = 'failed'
ORDER BY created_at;

SELECT post_id, telegram_message_id, created_at, retry_after, error_message
FROM comments
WHERE status = 'failed'
ORDER BY created_at;
```

## Резервное копирование

```bash
umask 077
docker compose exec -T postgres pg_dump -U migrator migrator > backup.sql
```

Сохраните `.env` и `session/` отдельно в защищённом месте. Эти файлы
содержат данные для входа. Для восстановления остановите мигратор и запустите
только PostgreSQL с подготовленной пустой базой. После успешного восстановления
запустите мигратор.

```bash
docker compose stop migrator
docker compose up -d --wait postgres &&
docker compose exec -T postgres psql -X -v ON_ERROR_STOP=1 -U migrator -d migrator < backup.sql &&
docker compose up -d migrator
```

## Место в Docker

```bash
docker system df -v
docker builder prune
docker image prune
```

Команды очистки действуют на общий кэш сборок и образы без тега в Docker.
Тома они сохраняют. `docker compose down --volumes` удаляет прогресс из
PostgreSQL, и при запуске на то же сообщество могут появиться дубликаты.

## Скрипты и Makefile

- `bash scripts/install.sh` готовит локальную копию и предлагает авторизацию.
  Перед запуском подготовьте [папку конвертации](../README.md#временные-файлы-медиа).
- `bash scripts/update.sh` сохраняет дамп БД и пересобирает мигратор.
- `bash scripts/monitor.sh` выводит статусы контейнеров и данные из БД.
- `bash scripts/uninstall.sh` после подтверждения удаляет Docker-сервисы
  и том PostgreSQL. Файлы проекта и сессии сохраняются.
- `make help` выводит доступные команды, включая `make test` и `make lint`.
