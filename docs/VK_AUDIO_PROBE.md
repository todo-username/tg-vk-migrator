# Диагностика переноса аудио Telegram → VK

Проверка реального VK остаётся за оператором. Локально проверены синтетические файлы и HTTP-обмен с тестовым сервером. Для вывода о поддержке нужны успешная публикация и чтение фактического вложения с совпадающими типом, владельцем и ID. Пост и комментарий проверяются независимо.

## Что делает мигратор

Мигратор загружает голосовые сообщения и музыку как видео MP4 с аудиодорожкой
и статичной карточкой. Для карточки используются доступные метаданные Telegram.
Перед отправкой проверяется длительность потоков. Подробности описаны в
[README](../README.md#перенос-медиа), [реализации карточки](../internal/service/audio_video.go)
и [маршруте загрузки](../internal/service/migration_service.go).

Диагностическая команда отдельно проверяет экспериментальные маршруты
документов и голосовых сообщений. Её результаты относятся к выбранному
токену, сообществу и файлу.

Без `-live` запускается только автономная проверка запуска утилиты.
Не публикуйте содержимое каталога диагностики. В квитанциях и журналах
могут оставаться идентификаторы тестового сообщества и вложений.

## Публичный контракт VK API

Схема VKCOM и SDK проекта используют API 5.199. Ниже приведены сведения из публичной схемы VKCOM. Пределы форматов, размеров и доступных прав проверяйте для конкретного маршрута. Проект по умолчанию запрашивает `wall photos video docs groups`. Для эксперимента с голосом нужен собственный токен приложения с доступом к сообщениям для выбранного диалога, где право `messages` должно быть доступно приложению. Для записи от имени сообщества нужны права на запись и комментарии на выбранной стене.

| Метод | Публичная схема и практическая граница |
| --- | --- |
| `audio.getUploadServer` | В каталоге `audio` опубликованы схемы объектов, методов загрузки в нём нет. Тип токена, права и условия выдачи сервера не подтверждены. Этап A проверяет историческое имя вызовом к официальному API с собственным токеном. [Каталог Audio](https://github.com/VKCOM/vk-api-schema/tree/master/audio) |
| `audio.save` | Публичного контракта сохранения дорожки в схеме нет. Нельзя подтвердить параметры, форматы и права. Диагностика этот метод не вызывает. [Каталог Audio](https://github.com/VKCOM/vk-api-schema/tree/master/audio) |
| `docs.getMessagesUploadServer` | Пользовательский/сообщества. Документирован `type=audio_message` и `peer_id`. VK может отказать в отправке в выбранный диалог. OGG/Opus передаётся как тестовый вход, а `link_ogg` и `link_mp3` в объекте описывают выходные ссылки. [Методы Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/methods.json), [объект audio_message](https://github.com/VKCOM/vk-api-schema/blob/master/messages/objects.json) |
| `docs.getWallUploadServer` | Пользовательский/сообщества. Сервер для документа на стену пользователя или сообщества. Для сообщества используется положительный `group_id`. Выдача URL подтверждает доступ к этому шагу. [Методы Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/methods.json) |
| `docs.save` | Пользовательский/сообщества. Нужна квитанция `file` предварительной загрузки, `title` опционален. Ответ различает `doc`, `audio_message`, `graffiti`. [Методы Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/methods.json), [ответы Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/responses.json) |
| `docs.getById` | Пользовательский/сообщества. Принимает `docs=owner_id_id` и возвращает документы. В объекте документа может быть ключ доступа. [Методы Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/methods.json), [объекты Docs](https://github.com/VKCOM/vk-api-schema/blob/master/docs/objects.json) |
| `wall.post` | Пользовательский. Сообщество задаётся отрицательным `owner_id`, публикация от его имени — `from_group=1`. Документированы ссылки на `audio` и `doc` в `attachments`. `audio_message` в типах вложений стены отсутствует. [Методы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/methods.json), [объекты Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/objects.json) |
| `wall.createComment` | Пользовательский/сообщества. Нужен `post_id`, для авторства сообщества `from_group=<положительный ID>`. Документированы `audio` и `doc` в `attachments`, синтаксис для `audio_message` в списке отсутствует. [Методы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/methods.json) |
| `wall.getById` | Пользовательский/сервисный по схеме. Принимает `posts=owner_id_post_id`. В ответе проверяются ID, владелец, `attachments[].type` и идентификаторы вложения. [Методы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/methods.json), [ответы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/responses.json) |
| `wall.getComment` | Пользовательский по схеме. Принимает `owner_id` и `comment_id`. Проверяется ID, `post_id`, когда он присутствует, и вложения. Возможен отказ чтения при ограничении комментариев. [Методы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/methods.json), [ответы Wall](https://github.com/VKCOM/vk-api-schema/blob/master/wall/responses.json) |

Открытые гипотезы:

- Доступен ли исторический Audio API собственному приложению и токену. Положительный ответ `audio.getUploadServer` позволяет утверждать только факт выдачи сервера. Для загрузки полноценного трека этим путём нужен подтверждённый официальный контракт сохранения.
- Получится ли сохранить короткое и длинное OGG/Opus как `audio_message` и принимает ли стена его идентификатор. Префикс `audio_message` и суффикс с полученным ключом проверяются как гипотеза о формате ссылки. Утилита использует тип, который вернул VK, без подмены на `doc` или `audio`.
- Проходят ли OGG, MP3, M4A, WAV, FLAC как документы на обоих размерах. Получение URL, успешный multipart, `docs.save` и `docs.getById` дают отдельные результаты.
- Отображает ли клиент VK вложение как аудиоплеер и сохраняются ли теги и качество после загрузки. Даже совпадение типа и ID через API не проверяет проигрывание и сохранность звука.

## Docker Compose

Команды выполняются из корня проекта в Bash. Используйте отдельное тестовое сообщество, свой токен и тестовый диалог. Для комментариев задайте ID отдельного тестового поста с включёнными комментариями. Положительный ID сообщества передаётся как `-group`. Для авторизации подойдёт уже заданный статический `VK_ACCESS_TOKEN` или **отдельный** файл VK ID, созданный штатным `vk_auth` с `VK_TOKEN_FILE`, указывающим в диагностический каталог. Команды перенаправляют `VK_TOKEN_FILE` в этот каталог, так что refresh не перезаписывает рабочую сессию. При использовании отдельной авторизации задайте права, доступные вашему приложению, и не копируйте рабочий refresh token.

```bash
umask 077
PROBE_DIR=$(mktemp -d "${TMPDIR:-/tmp}/vk-audio-probe.XXXXXX")
mkdir -p "$PROBE_DIR/samples"
CGO_ENABLED=0 GOOS=linux go build -mod=readonly -o "$PROBE_DIR/vk_audio_probe" ./cmd/vk_audio_probe
docker compose build migrator

docker compose run --rm --no-deps -T \
  -v "$PROBE_DIR:/probe" \
  -v "$PWD/scripts/vk_audio_fixtures.sh:/fixture.sh:ro" \
  --entrypoint /bin/sh migrator /fixture.sh /probe/samples

probe() {
  docker compose run --rm --no-deps -T \
    -e VK_TOKEN_FILE=/probe/vk_token.json \
    -v "$PROBE_DIR:/probe" \
    --entrypoint /probe/vk_audio_probe migrator "$@"
}
probe
```

Go собирает утилиту отдельно, а Compose запускает её из подключённого каталога `/probe`. Контейнер наследует bind mounts существующего сервиса. В частности, каталог `FFMPEG_HOST_TEMP_DIR` из `.env` должен существовать для запуска Compose. `--no-deps` и явный entrypoint запускают только выбранную команду. При наличии локальных FFmpeg и ffprobe генератор также запускается командой `sh scripts/vk_audio_fixtures.sh "$PROBE_DIR/samples"`.

### A. Доступность

```bash
read -r -p 'Положительный ID тестового сообщества VK: ' VK_TEST_GROUP
read -r -p 'ID разрешённого тестового диалога VK: ' VK_TEST_PEER
probe -stage A -live -group "$VK_TEST_GROUP" -peer "$VK_TEST_PEER"
```

A делает только получение адресов серверов. `-peer` можно опустить, чтобы пропустить проверку voice. При наличии файла VK ID библиотека может обновить диагностический токен. Отказ Audio API даст ненулевой exit code даже при доступности Docs. Доступ к операциям записи устанавливается на этапах B и C.

### B. Загрузка

Команды можно запускать по одному файлу. В примере каждая пара «маршрут + образец» получает свой каталог и использует исходные байты. OGG передаётся в оба маршрута с одинаковым именем и MIME.

```bash
for sample in voice-short voice-long; do
  probe -stage B -live -group "$VK_TEST_GROUP" -peer "$VK_TEST_PEER" \
    -mode voice -case "native-$sample" -file "/probe/samples/$sample.ogg" || break
done

for sample in voice-short.ogg voice-long.ogg \
  stereo-short.mp3 stereo-short.m4a stereo-short.wav stereo-short.flac \
  stereo-long.mp3 stereo-long.m4a stereo-long.wav stereo-long.flac; do
  label="doc-${sample%.*}-${sample##*.}"
  probe -stage B -live -group "$VK_TEST_GROUP" \
    -mode doc -case "$label" -file "/probe/samples/$sample" || break
done
```

Если одна итерация завершилась ошибкой, изучите её журнал и запускайте оставшиеся случаи вручную с их именами. При неопределённом исходе не повторяйте операцию с новым именем, пока не проверите, возник ли объект. Если `docs.getById` отказал после сохранения, ID и закрытое состояние объекта уже записаны.

### C. Публикация и чтение

Повторите эти две команды для каждого сохранённого объекта, используя соответствующее имя из B. Успех или отказ поста не препятствует независимому эксперименту с комментарием под заранее подготовленным тестовым постом.

```bash
read -r -p 'ID отдельного тестового поста для комментариев: ' VK_TEST_POST
CASE=doc-stereo-short-flac
probe -stage C -live -group "$VK_TEST_GROUP" -case "$CASE" -target post
probe -stage C -live -group "$VK_TEST_GROUP" -case "$CASE" -target comment -post "$VK_TEST_POST"
```

В журнале C ожидаются ID публикации, событие чтения и список фактических вложений. `same_object_and_type=true` требует совпадения типа, ID и владельца. Пустой список, другой тип или другой объект видны в JSON и завершают проверку ненулевым кодом. Для повторного **чтения** без создания объектов:

```bash
read -r -p 'ID уже созданного тестового поста: ' VK_CREATED_POST
probe -stage A -live -group "$VK_TEST_GROUP" -target post -id "$VK_CREATED_POST"

read -r -p 'ID уже созданного тестового комментария: ' VK_CREATED_COMMENT
probe -stage A -live -group "$VK_TEST_GROUP" -target comment \
  -post "$VK_TEST_POST" -id "$VK_CREATED_COMMENT"
```

## Результаты и диагностика

- Команда переиспользует `vk.Client`, его провайдер токена, версию API, URL методов, HTTP-клиент и лимитер. Отдельный HTTP-путь сохраняет статус и делает одну попытку на этап. Дедлайн API 1 мин включает авторизацию и ожидание лимитера. Для multipart действует 3 мин. Диагностика принимает только HTTPS-адрес загрузки и фиксирует редирект как отдельный HTTP-отказ.
- JSONL содержит стадию, метод, миллисекунды, HTTP-статус, код VK, безопасное описание и для B/C формат и размер. `temporary_failure` на multipart включает 504 и сетевые таймауты. `format_rejected` выставляется при явном отказе содержимого. `access_denied`, `rate_limited`, `publication_rejected` и `unknown_outcome` учитываются независимо. Код HTTP 0 означает отсутствие HTTP-ответа.
- ID сохранённых документов, постов и комментариев печатаются для последующей ручной очистки. В `state/<case>/object.json` сохраняется ключ доступа, если он выдан VK. Файл создаётся с правами 0600, каталог случая с 0700. JSONL и ошибки содержат только признак наличия ключа. Храните каталог `PROBE_DIR` локально. Маркеры попыток предотвращают повтор того же случая после сбоя или параллельного запуска с тем же каталогом. При неизвестном результате они намеренно остаются. Автоматического удаления и обращения к БД нет.
- Скрипт создаёт короткие и длинные синтетические образцы. Он сверяет PCM для WAV и FLAC и проверяет декодирование всех файлов. Утилита отправляет эти образцы исходными байтами.
