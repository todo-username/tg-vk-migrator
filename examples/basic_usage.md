# Пример переноса одного канала

Создайте `.env` по [быстрому старту](../QUICKSTART.md). Подставьте свои
параметры приложения Telegram, ID канала и сообщества VK.

```dotenv
TELEGRAM_API_ID=123456
TELEGRAM_API_HASH=your_api_hash
CHANNEL_MAPPINGS={"-1001234567890":123456789}
VK_CLIENT_ID=12345678
VK_REDIRECT_URI=http://localhost:8765/callback
```

Подготовьте [папку конвертации](../README.md#временные-файлы-медиа) до
запуска первого контейнера. После регистрации доверенного callback создайте
сессии, если их ещё нет, и запустите сервис.

```bash
docker compose build migrator
docker compose run --rm --no-deps migrator ./create_session
docker compose run --rm --no-deps migrator ./vk_auth
docker compose up -d --wait
docker compose logs -f --tail=100 migrator
```

Чтобы догрузить комментарии к опубликованному посту Telegram с ID `42`:

```bash
docker compose exec -T migrator ./migrator backfill-comments -1001234567890 42
```

Для точечной публикации активной публичной сторис Telegram с ID `3`:

```bash
docker compose exec -T migrator ./migrator migrate-story -1001234567890 3
```

ID канала, поста и сторис в примерах замените на свои.
