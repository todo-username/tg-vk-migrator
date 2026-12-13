# Быстрый старт

Все команды выполняются из корня проекта. Нужны Linux, Docker Engine с Compose,
аккаунт Telegram с доступом к исходному каналу и аккаунт ВК с правом публикации
в целевом сообществе.

Для создания ключа по примеру нужен OpenSSL. Если перенос уже начат,
сначала восстановите связанную с ним базу и каталог сессии.

1. Если `.env` ещё нет, скопируйте пример.

   ```bash
   (umask 077 && cp -n .env.example .env)
   ```

   Заполните `TELEGRAM_API_ID`, `TELEGRAM_API_HASH`, `CHANNEL_MAPPINGS` и
   параметры авторизации ВК. Для новой базы задайте пароль по [правилам PostgreSQL](README.md#подключение-postgresql). В `CHANNEL_MAPPINGS` укажите ID Telegram-канала и
   положительный ID сообщества ВК. Пример и пояснения есть в [README](README.md#запуск-в-docker).

2. Создайте [ключ журнала документов](README.md#ключ-журнала-документов)
   или верните исходный ключ из резервной копии. Подготовьте [папку конвертации](README.md#временные-файлы-медиа). Сделайте
   это до первого запуска любого контейнера мигратора, включая утилиты
   авторизации. Затем проверьте конфигурацию и соберите образ.

   ```bash
   docker compose config --quiet
   docker compose build migrator
   ```

3. Если `session/session.json` ещё нет, создайте сессию Telegram.

   ```bash
   docker compose run --rm --no-deps migrator ./create_session
   ```

4. Для VK ID укажите `VK_CLIENT_ID` и зарегистрированный `VK_REDIRECT_URI`.
   Если `session/vk_token.json` ещё нет, запустите авторизацию и откройте
   ссылку из терминала.

   ```bash
   docker compose run --rm --no-deps migrator ./vk_auth
   ```

   При использовании статического пользовательского `VK_ACCESS_TOKEN`
   достаточно задать его в `.env`. Уже существующий файл VK ID имеет приоритет.

5. Запустите Compose и проверьте журнал.

   ```bash
   docker compose up -d --wait
   docker compose logs -f --tail=100 migrator
   ```

После изменения кода используйте `docker compose up -d --build migrator`.
Обычное обновление сохраняет том PostgreSQL и файлы в `session/`. Если менялся
только `.env` или Compose, достаточно `docker compose up -d migrator`.

Для остановки используйте `docker compose stop -t 120 migrator`.
Проверьте [очереди и незавершённые операции](docs/COMMANDS.md#очередь-одной-пары)
перед повторным запуском. Если исторические исправления остановлены из-за
CAPTCHA, сохраните исходный ключ и журнал. Выберите действие по статусу
операции в [инструкции восстановления](docs/COMMANDS.md#captcha-исторических-исправлений).

Дополнительные проверки и команды собраны в [чек-листе](docs/CHECKLIST.md)
и [справочнике команд](docs/COMMANDS.md).
