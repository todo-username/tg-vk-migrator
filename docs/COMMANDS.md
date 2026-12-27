# Команды мигратора

Все Docker-команды выполняются из корня проекта. Для авторизации и списка
переменных см. [README](../README.md).

## Контейнеры

Выберите нужную команду. Это отдельные операции, запускать весь блок подряд не нужно.

```bash
docker compose config --quiet
docker compose up -d --wait
docker compose ps
docker compose logs -f --tail=100 migrator
docker compose up -d --build migrator
docker compose restart migrator
docker compose stop migrator
```

Для выгрузки журнала в новый закрытый файл используйте Bash.
Перед передачей удалите идентификаторы, ссылки, текст сообщений и данные доступа.

```bash
(umask 077 && set -C && docker compose logs --no-color --since 1h migrator > migrator.log)
```

Для плановой остановки дайте время завершить текущие операции, например
`docker compose stop -t 120 migrator`. После прерывания проверьте журнал,
резервации и сохранённые ID. Не запускайте вторую копию на той же базе.

`restart` запускает тот же контейнер. Для нового кода используйте `up --build`,
для изменений только в `.env` или Compose — `up -d migrator`.
Обычное обновление сохраняет PostgreSQL и каталог `session/`. Миграции
схемы выполняются при запуске приложения.

## Правила запуска

Примеры рассчитаны на Bash. Замените условные ID своими и сверяйте пару
Telegram → VK перед каждой операцией. Без команды `./migrator` запускает
постоянный перенос. **Неизвестный первый аргумент, включая `--help`,
может запустить сервис.** Используйте только названия из справочника.

Для первичной настройки `./create_session` и `./vk_auth` запускаются без аргументов, интерактивно.
Первая утилита создаёт сессию Telegram, вторая получает и сохраняет токен VK ID.
Для новой установки нужны реквизиты приложений, доступ к аккаунтам и закрытый
каталог сессии. Не перезаписывайте используемую авторизацию. См. [установку](../README.md#запуск-в-docker).

```bash
docker compose run --rm --no-deps migrator ./create_session
docker compose run --rm --no-deps migrator ./vk_auth
```

Для адресных операций сначала сделайте [резервную копию](#резервное-копирование),
остановите фоновые процессы этой базы и оставьте PostgreSQL доступным.
Следующая функция Bash запускает одноразовый контейнер с теми же настройками.
Пути в аргументах указываются внутри контейнера. В Compose каталог
`./session` доступен как `/root/session`. Защитите все входные и выходные файлы.

```bash
docker compose stop migrator
docker compose up -d --wait postgres
run_migration_command() {
  docker compose run --rm --no-deps migrator ./migrator "$@"
}
```

Ниже приведены независимые примеры. Не запускайте их подряд. После сверки
результата возобновите обычную работу командой `docker compose up -d migrator`.

## Повторный перенос

```bash
run_migration_command backfill-comments -1001234567890 42
run_migration_command migrate-story -1001234567890 3
```

- `backfill-comments [--force] <канал> <пост>` перечитывает обсуждение уже
  опубликованного поста, может допубликовать комментарии и исправить вложения.
  Для альбома нужен ID первого сообщения Telegram. По умолчанию учитывает
  ранее отправленные группы. `--force` включает их повторную обработку,
  не снимает защиту от неопределённых результатов.
- `migrate-story <канал> <сторис>` переносит одну активную публичную сторис
  Telegram с разрешённой пересылкой. Повтор использует сохранённый результат.
  Действующая резервация или ожидание повтора могут помешать операции.
  Общий обработчик принимает `--force`, но для сторис этот флаг не действует.

## Исправление ссылки

`repair-link --request <путь> [--apply]` проверяет одну опубликованную запись
настроенной пары. Без `--apply` выполняется предварительная сверка. Нужен один
JSON-объект без дополнительных полей. Пример для `session/repair-link.json`:

```json
{
  "telegram_channel_id": -1001234567890,
  "vk_group_id": 123456789,
  "vk_post_id": 201,
  "vk_comment_id": 202,
  "telegram_url": "https://t.me/fixture_channel/42?single",
  "telegram_channel_username": "fixture_channel",
  "expected_text": "Источник https://t.me/fixture_channel/42?single"
}
```

Для поста опустите `vk_comment_id` или укажите 0. Для публичной ссылки
нужен username без `@`, для ссылки с числовым ID достаточно совпадения
канала. Укажите полный ожидаемый текст, включая подпись, переносы строк
и точный URL. Для цели нужна подтверждённая привязка в этой паре.

```bash
run_migration_command repair-link --request /root/session/repair-link.json
```

Сверьте `desired_text`, `changed_or_would_change` и запись в VK.
Добавьте в исходный JSON поле `expected_vk_state` со значением `vk_state`
из результата. Только после проверки примените правку на месте.

```bash
run_migration_command repair-link --request /root/session/repair-link.json --apply
```

При конфликте повторно прочитайте запись и проверьте пользовательские изменения.
Не подменяйте ожидаемое состояние для обхода проверки.

### Подтверждение исторического конфликта комментария

Для версий 5 и 6 с одним документом или одной фотографией используйте отдельный
запрос. Укажите проверенные значения `reply` и `parents_stack` из диагностики.
При отсутствии ответа укажите 0 и пустой массив. Пример для одной записи в
`session/review.json`:

```json
{
  "telegram_channel_id": -1001234567890,
  "vk_group_id": 123456789,
  "vk_post_id": 201,
  "vk_comment_id": 202,
  "historical_conflict": {"version": 5, "reply": 12, "parents_stack": [11]}
}
```

```bash
run_migration_command repair-link --request /root/session/review.json
```

Проверьте исходный план и результат сверки. Старый хеш не позволяет восстановить
исходные ключи доступа. Подтверждение принимает проверенное сейчас состояние
вложений и ответа за основание для дальнейшей обработки. Добавьте на верхнем
уровне JSON поле `expected_vk_state` со значением `vk_state` из предварительной
сверки. Для подтверждения требуется режим исторических исправлений `true`.

```bash
run_migration_command repair-link --request /root/session/review.json --apply
```

Команда повторяет сверку и сохраняет исходный план в `OriginalPlan`. Состояние
`done` означает, что нужный текст уже установлен. При `waiting` правку выполнит
исторический обработчик после обычных проверок. Сама команда ничего не редактирует
в VK. При отсутствии доказательств содержимого копии или расхождении ответов
оставьте конфликт для отдельной проверки.

## Фотографии

Каждый пример показывает все необходимые аргументы. `--post-id`,
`--media-id` и `--comment-id` обозначают внутренние ключи таблиц `posts`,
`media` и `comments`. `--channel-id` — ключ из `CHANNEL_MAPPINGS`,
`--tg-post-id` — ID исходного поста Telegram, `--tg-media-id` — ID сообщения
с фото, `--vk-post-id` — ID поста VK без владельца. Индекс внутри сообщения
считается с нуля. Причина обязательна для исключения, при возврате не нужна.

```bash
run_migration_command exclude-album-photo --post-id 11 --tg-post-id 101 \
  --media-id 22 --tg-media-id 103 --reason 'Фото недоступно после проверки'
run_migration_command restore-album-photo --channel-id -1001234567890 \
  --tg-post-id 101 --media-id 22 --vk-post-id 201
```

Исключение разрешает продолжить ещё не опубликованный альбом без одного
недоступного фото. Требуется от 2 до 10 фото или видео без опроса и незавершённых загрузок.
Восстановление редактирует существующую запись после
проверки соответствия. Сначала убедитесь, что исходное фото снова доступно.

```bash
photo_args=(--channel-id -1001234567890 --post-id 11 --tg-post-id 101
  --vk-post-id 201 --comment-id 33 --tg-media-id 105 --index 0)
run_migration_command exclude-comment-photo "${photo_args[@]}" --reason 'Фото недоступно'
run_migration_command restore-comment-photo "${photo_args[@]}"
```

Исключение проверяет фото ещё не опубликованного комментария до фиксации
плана частей. Возврат проверяет идентичность фото и редактирует подходящую
часть с учётом порядка. При конфликте не создавайте заменяющий комментарий.
См. [ограничения восстановления](../README.md#недоступное-фото-комментария).

## CAPTCHA исторических исправлений

Запись появляется при новой попытке `wall.edit` или `wall.editComment`.
Ранее полученные ошибки 14 без сохранённого состояния восстановить по логам нельзя.
Для одного VK-клиента все пары используют общий каталог `session`.
Сохраняйте его при пересоздании контейнера, включая исходный `vk-captcha.key`
(32 байта, права `0600`) и зашифрованный `vk-historical-edit.v1`.
Не удаляйте журнал и не запускайте старую версию с включённым проходом,
пока операция заблокирована.

Статус можно получить в работающем контейнере без обращения к VK.

```bash
docker compose exec migrator ./migrator vk-historical-captcha status
```

Для восстановления используйте описанную выше функцию `run_migration_command`
при остановленном фоновом миграторе. Нужны исходная пара
и режим `VK_REPAIR_HISTORICAL_LINKS=true`. Сверьте ID и подставьте
значение `operation` из статуса. Выберите одну команду по состоянию.

```bash
op='ЗНАЧЕНИЕ_ИЗ_СТАТУСА'
run_migration_command vk-historical-captcha check --operation "$op"
DATABASE_URL="$DATABASE_URL" go run ./cmd/migrator vk-historical-captcha resume-web --operation "$op"
run_migration_command vk-historical-captcha retry --operation "$op"
```

- `check` сверяет запись без редактирования VK. Если результат уже применён
  и подтверждён, команда завершает операцию в БД и снимает блокировку.
  В состоянии `hold` команда только сверяет результат, карантин сохраняется.
  Для `sent` начните с этой команды.
- Для `captcha` запустите `resume-web` нативно из корня проекта с
  [локальным DATABASE_URL](../README.md#запуск-вне-docker).
  Из примера возьмите только присваивание `DATABASE_URL`. Используйте тот же каталог сессии, ключ журнала и токен. Откройте одноразовый локальный адрес
  в браузере на той же машине или через защищённый SSH-туннель. Пройдите
  виджет VK или введите код с картинки вручную. Не пересылайте адрес и ответ.
  Откройте страницу до напечатанного в терминале срока. Для исторической правки
  локальное окно составляет пять минут от исходного запроса к VK. Перезагрузка
  страницы и повтор того же challenge не продлевают срок.
  Закрытие страницы не подтверждает правку. Сверьте итог в терминале.
  Для `type_1` Chromium и Firefox подтвердили блокировку iframe
  `https://id.vk.com/` политикой `frame-ancestors` самого VK. При открытии
  страницы отдельно зелёная галочка не завершает операцию: браузер
  отклоняет `postMessage` из-за несовпадения origin. В документированном
  [сценарии Web SDK](https://dev.vk.com/ru/vkcaptcha/web/scenario) ответ
  возвращается из iframe. [Сценарий server-to-server](https://dev.vk.com/ru/vkcaptcha/servertoserver)
  описывает повтор запроса после получения ответа от SDK. Для заблокированного
  `type_1` оставьте операцию заблокированной до ответа VK о поддерживаемом
  способе ручного прохождения из standalone-приложения.
  Для `type_2` сохраняется состояние `unsupported`. При обращении в VK
  приложите метод API, код ошибки, тип проверки и фиксированные этапы из
  консоли. Не передавайте HAR, одноразовые адреса и значения параметров проверки.
- Для `expired` или неподтверждённого `sent` команда `retry` после новой
  сверки может **применить правку** или получить новую CAPTCHA.
  Для `retry` требуется действующий исходный токен. После смены токена VK ID
  применимы условия `renew` ниже.
  При повторной CAPTCHA снова запросите статус.
- Для `unsupported`, смены токена или расхождений с планом автоматического
  продолжения нет. Не сбрасывайте план или блокировку.

После подтверждения верните фоновый мигратор в работу. Остальные записи
`waiting` выбираются в обычном порядке с сохранёнными сроками повторов.

### Штатное обновление VK ID

Новые операции сохраняют в зашифрованном журнале ID пользователя и отпечаток
приложения и устройства. Если в старом журнале `vkid_bound=false` и ещё
доступен **исходный** файл VK ID, до обновления выполните один раз

```bash
run_migration_command vk-historical-captcha bind --operation "$op"
```

Команда проверяет точный хеш даже у просроченного токена, без запросов к VK.
Если исходный файл уже заменён и привязки нет, используйте карантин.
Статический токен по-прежнему требует точного совпадения.

Обновите существующий файл через `TokenSource` в одноразовом контейнере
из образа с новой командой. На время обновления остановите все процессы,
которые могут записать тот же файл `VK_TOKEN_FILE`. Команда обновляет файл
даже при действующем access token и не запускает миграцию.

```bash
docker compose run --rm --no-deps migrator ./vk_auth refresh
run_migration_command vk-historical-captcha check --operation "$op"
```

Команда обновления не требует `VK_CLIENT_ID` из окружения: приложение и
устройство берутся из сохранённой авторизации. При отказе VK ID сохраните
исходный файл. Повторный интерактивный вход может изменить устройство и
потребовать карантина для операции, привязанной к прежней авторизации.

После обновления `check` сверяет результат. Сверяются приложение,
устройство и пользователь, включая ответ `users.get`. Прежнюю CAPTCHA
с новым токеном отправить нельзя. Если результат не применён, исходный
текст и контрольное состояние совпадают, состояние `expired` или `sent`
и снятие ограничений VK подтверждено, можно явно запросить **новую правку**

```bash
run_migration_command vk-historical-captcha renew --operation "$op" --confirm --confirm-platform-clear
```

При новой CAPTCHA снова проверьте `status` и используйте `resume-web`.
Команды восстановления сами не обновляют токены.

Перед правкой комментария через `retry` или `renew` мигратор проверяет
`can_edit` в ответе VK. Если поле отсутствует или редактирование не разрешено,
мигратор сообщает об этом и не отправляет `wall.editComment`. Журнал, карантин
и глобальная блокировка сохраняются. `check` по-прежнему позволяет сверить
результат без записи в VK. [Схема объектов VK API](https://github.com/VKCOM/vk-api-schema/blob/master/wall/objects.json)

Если VK вернул код ошибки на этапе `vk_apply`, `retry` и `renew` показывают
числовой код и фиксированное описание. Код 15 означает отказ в доступе
и сам по себе не устанавливает причину отказа или срок редактирования.
Возможность правки определяется по ответу VK для конкретного комментария.
Срок в 48 часов здесь не используется как правило VK API.

### Карантин одной операции

Сохраните значение `op`. Для изоляции записи укажите одну проверенную причину
из `text`, `attachments`, `reply`, `unsupported`, `authorization`, `uncertain`.

```bash
run_migration_command vk-historical-captcha quarantine --operation "$op" --reason authorization --confirm
```

План остаётся в БД со статусом `quarantined`, причина сохраняется в зашифрованном
журнале. При ошибке фиксации повторите ту же команду. Все исторические правки
остаются на паузе. Только после независимого подтверждения снятия ограничений VK
разрешите обработку остальных записей. Для текущей операции в `hold`
сначала проверьте статус и при доступной исходной авторизации выполните
сверку. Команда `release` снимает общую паузу и сохраняет карантин записи.

```bash
op=IAU7V2F6VKD5JUUPEQM3OMNEWD
run_migration_command vk-historical-captcha status --operation "$op"
run_migration_command vk-historical-captcha check --operation "$op"
```

```bash
run_migration_command vk-historical-captcha release --operation "$op" --confirm-platform-clear
run_migration_command vk-historical-captcha status --operation "$op"
```

Команды `release` и `status` работают без токена и запросов к VK. Сохраняйте архивы
`session/vk-historical-edit.v1.<operation>` с ключом. Не запускайте прежний
бинарник с включённым проходом при наличии карантина. Для ручной сверки
архива при отсутствии другой активной операции выполните

```bash
run_migration_command vk-historical-captcha restore --operation "$op" --confirm
run_migration_command vk-historical-captcha check --operation "$op"
```

`restore` снова приостанавливает остальную очередь. Запись не возвращается
в автоматическую обработку. При сохраняющемся конфликте или неподдерживаемой
проверке повторите карантин. Не подтверждайте снятие ограничений без проверки.

## Документы комментариев

Для каждой операции обязательны восемь параметров. Их смысл совпадает
с аргументами фото комментария, дополнительно нужен положительный ID сообщества.
Сверьте их с одной незавершённой загрузкой. Ключ журнала должен быть исходным.

```bash
target=(--channel-id -1001234567890 --group-id 123456789 --post-id 11
  --tg-post-id 101 --vk-post-id 201 --comment-id 33 --tg-media-id 105 --index 0)
```

### CAPTCHA

Синтаксис — `vk-document-captcha <действие> "${target[@]}"` с дополнительными
флагами по примерам ниже. Выберите действие по состоянию. Команда ограничена
шестью минутами. Для продолжения сохранения нужен тот же токен, с которым
начиналась операция. При восстановлении CLI не обновляет просроченный файл VK ID.

```bash
run_migration_command vk-document-captcha status "${target[@]}"
run_migration_command vk-document-captcha show "${target[@]}" --challenge-file /root/session/challenge.txt
DATABASE_URL="$DATABASE_URL" go run ./cmd/migrator vk-document-captcha resume-web "${target[@]}"
run_migration_command vk-document-captcha resume "${target[@]}"
```

- `status` показывает этап, использование обновления и доступность браузерной проверки.
  Для `sent` результат отправки не определён. Не повторяйте её вслепую.
- `show` сохраняет адрес проверки в новый файл с правами `0600`. Не пересылайте его.
- `resume-web` для `captcha` запускается нативно с тем же каталогом сессии, ключом, токеном и локальным `DATABASE_URL`. Сервер слушает loopback. Откройте
  напечатанный адрес на той же машине, завершите официальный виджет вручную.
  Для VPS нужен защищённый доступ к этому локальному порту. При закрытии виджета,
  истечении проверки или отсутствии необходимых данных подтверждения операция
  может остаться заблокированной. На браузерный виджет действуют те же
  ограничения встраивания и доставки результата, что и при исторических
  исправлениях. Классический ответ картинкой CLI не принимает.
  Успешная проверка разрешает продолжение исходного `docs.save`.
- `resume` сверяет сохранённую квитанцию `receipt` и записывает подтверждённое
  вложение. Не заменяет браузерную проверку.

**Следующие действия связаны с риском дублирования.** Сначала отдельно проверьте
документы и ветку в VK. Совпадения названия или отсутствия файла на одной странице
недостаточно. Флаг подтверждения обязателен для обоих действий.

```bash
run_migration_command vk-document-captcha refresh-challenge "${target[@]}" --accept-duplicate-risk
run_migration_command vk-document-captcha rearm-legacy "${target[@]}" --accept-duplicate-risk
```

`refresh-challenge` допускает однократное обновление на этапе `captcha`
при наличии данных исходной загрузки. Повтор может привести к сохранению
документа. `rearm-legacy` разрешает новую попытку старой резервации без
пригодного состояния журнала. После операции проверьте результат перед запуском очереди.

### Экспорт и привязка GIF

Обе команды используют `DATABASE_URL` непосредственно из окружения процесса.
Compose передаёт его в контейнер. Помимо общей цели обязательны все показанные
параметры. Для экспорта положите исходный MP4 или WebM-стикер в закрытый каталог.

```bash
run_migration_command export-document-gif "${target[@]}" \
  --journal-key /root/session/vk-captcha.key \
  --input /root/session/source.webm --output /root/session/verified.gif
```

Команда повторяет конвертацию и создаёт новый файл с правами `0600` только
при совпадении размера и SHA-256 с журналом. Экспорт ничего не публикует.
При несовпадении проверьте исходник и версию конвертера.

Если в VK уже есть идентичный GIF, повторная загрузка не нужна. Убедитесь,
что комментарий не опубликован и результат его публикации не остаётся
неопределённым. Нужна сохранённая стадия `captcha` без присвоенного ID
документа. Подготовьте доверенный файл исходного токена и действующий токен
VK ID того же пользователя и приложения. Исходный токен сверяется по хешу.

```bash
run_migration_command adopt-document-gif "${target[@]}" \
  --document-id=-123456789_301 --journal-key /root/session/vk-captcha.key \
  --original-token-file /root/session/original-token.json \
  --token-file /root/session/vk_token.json --confirm-not-published
```

Формат ID — `owner_id_doc_id`, владелец — сообщество с отрицательным
ID или исходный пользователь. Команда проверяет пользователя, владельца,
название, формат, размер и содержимое документа и закрепляет вложение
за сохранённой позицией в БД. Она не публикует комментарий. Повторная
проверка уже выполненной привязки требует совпадения документа.

## Диагностические утилиты

Собираются отдельно. Без `-live` обе команды завершаются без обращения к VK.

```bash
go run ./cmd/vk_audio_probe
go run ./cmd/vk_poll_probe
```

Внешние проверки проводите только в отдельном сообществе с тестовой
авторизацией. При локальном запуске задайте `VK_TOKEN_FILE` в окружении
процесса. По умолчанию обе утилиты ищут `session/vk_token.json` и только
при отсутствии файла используют `VK_ACCESS_TOKEN`. Для `-live` нужен положительный `-group`. Не удаляйте
квитанции между попытками. Диагностика может создавать объекты в VK.

### Диагностика аудио

`vk_audio_probe` проверяет загрузку исходного файла как документа или
голосового сообщения. Обычный [перенос аудио](../README.md#перенос-медиа)
по-прежнему создаёт MP4. Утилита не обращается к БД мигратора. По умолчанию
действуют `-stage A -mode doc -target post -state /probe/state`.

**Этап B сохраняет файл в VK, этап C создаёт пост или комментарий.**
Используйте тестовое сообщество с правами публикации и комментирования.
Для голосовых нужен разрешённый тестовый диалог и доступ приложения к
сообщениям (`messages`). Поддержка `audio_message` на стене не гарантирована.

Пример для Bash, Go и готового образа Compose. Подготовьте
[каталог конвертации](../README.md#временные-файлы-медиа). Сохраните путь
к закрытому каталогу до конца проверки. Для отдельной авторизации создайте
в нём токен VK ID тестового аккаунта. Рабочий refresh token не копируйте.

```bash
umask 077
mkdir -p tmp
PROBE_DIR=$(mktemp -d "$PWD/tmp/vk-audio-probe.XXXXXXXX") || exit 1
CGO_ENABLED=0 GOOS=linux go build -mod=readonly -o "$PROBE_DIR/vk_audio_probe" ./cmd/vk_audio_probe
docker compose run --rm --no-deps -v "$PROBE_DIR:/probe" \
  -e VK_TOKEN_FILE=/probe/vk_token.json migrator ./vk_auth
docker compose run --rm --no-deps -T -v "$PROBE_DIR:/probe" \
  -v "$PWD/scripts/vk_audio_fixtures.sh:/fixture.sh:ro" \
  --entrypoint /bin/sh migrator /fixture.sh /probe/samples

run_audio_probe() {
  docker compose run --rm --no-deps -T -v "$PROBE_DIR:/probe" \
    -e VK_ACCESS_TOKEN= -e VK_TOKEN_FILE=/probe/vk_token.json \
    --entrypoint /probe/vk_audio_probe migrator "$@"
}
run_audio_probe
```

При локальных FFmpeg и ffprobe образцы можно подготовить командой
`sh scripts/vk_audio_fixtures.sh "$PROBE_DIR/samples"`. При запуске без
Compose передайте путь к закрытому каталогу через `-state` на обоих этапах B и C.

**A. Доступ и чтение.** Подставьте свои тестовые ID. Без `-id` проверяются
серверы загрузки. Уберите `-peer`, если голосовые не нужны. Отказ Audio API
может дать ненулевой код завершения даже при доступности Docs. Выдача адреса
сервера не подтверждает возможность публикации.

```bash
VK_TEST_GROUP=123456789
VK_TEST_PEER=2000000001
VK_TEST_POST=42
run_audio_probe -live -stage A -group "$VK_TEST_GROUP" -peer "$VK_TEST_PEER"
```

**B. Загрузка.** Для каждой загрузки нужен уникальный `-case`. Применяйте
латинские буквы и цифры, после первого символа допустимы также `-` и `_`.
Предел имени случая и имени файла без расширения — 64 символа.
Утилита принимает непустые файлы до 128 МиБ. Для `doc` подходят OGG, MP3,
M4A, WAV и FLAC, для `voice` используйте OGG/Opus и укажите `-peer`.

```bash
run_audio_probe -live -stage B -group "$VK_TEST_GROUP" -mode doc \
  -case doc-short -file /probe/samples/stereo-short.flac
run_audio_probe -live -stage B -group "$VK_TEST_GROUP" -mode voice \
  -peer "$VK_TEST_PEER" -case voice-short -file /probe/samples/voice-short.ogg
```

**C. Публикация и сверка.** Используйте группу и имя успешной загрузки B.
Пост и комментарий проверяются независимо. Для комментария укажите
существующий тестовый пост с открытым обсуждением.

```bash
run_audio_probe -live -stage C -group "$VK_TEST_GROUP" -case doc-short -target post
run_audio_probe -live -stage C -group "$VK_TEST_GROUP" -case doc-short \
  -target comment -post "$VK_TEST_POST"
```

В JSON-отчёте `same_object_and_type=true` подтверждает совпадение типа,
владельца и ID вложения при повторном чтении. Для сверки без новой публикации
подставьте выведенные ID вместо 43 и 44.

```bash
run_audio_probe -live -stage A -group "$VK_TEST_GROUP" -target post -id 43
run_audio_probe -live -stage A -group "$VK_TEST_GROUP" -target comment -post "$VK_TEST_POST" -id 44
```

Для каждого шага выполняется одна попытка. Таймаут API — минута,
передачи файла — три минуты. Для загрузки нужен HTTPS, переходы по редиректам
отключены. В JSONL смотрите метод, время, код VK и HTTP-статус. Ноль означает,
что HTTP-ответ не получен. Имя случая входит в текст публикации.

Сохраните выведенные ID даже при ошибке чтения или записи квитанции.
В `state/<case>/object.json` может находиться ключ доступа. Не публикуйте
каталог и журналы. При таймауте или `unknown_outcome` сначала проверьте VK.
Не удаляйте маркеры `.attempt` и не меняйте `-case` для обхода защиты от
повторной отправки. Тестовые объекты удаляются вручную.

### Диагностика опросов

`vk_poll_probe` по умолчанию использует `-mode inspect -state-dir /root/session`.
Для чтения нужен `-poll`. Режимы `with-text` и `without-text` создают
тестовый опрос и запись с подписью или без неё, не принимают существующий
`-poll` и требуют постоянного закрытого каталога квитанций.

```bash
go run ./cmd/vk_poll_probe -live -mode inspect -group 123456789 -poll 301
go run ./cmd/vk_poll_probe -live -mode with-text -group 123456789 -state-dir ./session/probe
```

## PostgreSQL

```bash
docker compose exec postgres sh -c 'exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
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

### Очередь одной пары

В открытом `psql` задайте свои ID. Запросы ниже только читают данные.
Сверьте первую строку с журналом, сроком повтора и состояниями комментариев.
Незавершённая резервация требует проверки результата операции в VK.

```sql
\set channel -1001234567890
\set group_id 123456789

SELECT id, telegram_message_id, vk_post_id, status, retry_after,
       vk_publication_pending, vk_poll_pending
FROM posts
WHERE telegram_channel_id = :channel AND vk_group_id = :group_id
  AND status <> 'skipped'
  AND (status <> 'completed' OR EXISTS (
    SELECT 1 FROM comments c WHERE c.post_id = posts.id AND c.status <> 'completed'))
ORDER BY created_at, telegram_message_id, id LIMIT 10;

SELECT m.id, m.post_id, m.telegram_message_id, m.status, m.vk_upload_pending,
       m.exclusion_reason <> '' AND m.restored_at IS NULL AS excluded
FROM media m JOIN posts p ON p.id = m.post_id
WHERE p.telegram_channel_id = :channel AND p.vk_group_id = :group_id
  AND (m.status <> 'completed' OR m.vk_upload_pending
       OR (m.exclusion_reason <> '' AND m.restored_at IS NULL));

SELECT c.id, c.post_id, c.telegram_message_id, c.status, c.vk_publication_pending,
       c.vk_media_uploads->'excluded_photo'->>'slot' AS excluded_slot
FROM comments c JOIN posts p ON p.id = c.post_id
WHERE p.telegram_channel_id = :channel AND p.vk_group_id = :group_id
  AND (c.status <> 'completed' OR c.vk_publication_pending
       OR c.vk_media_uploads->'excluded_photo'->>'restored' = 'false');

SELECT count(*) AS pending_links, min(e.next_attempt_at) AS next_check
FROM post_link_edits e JOIN posts p ON p.id = e.post_id
WHERE p.telegram_channel_id = :channel AND p.vk_group_id = :group_id;
```

Проверьте отдельно пропущенные посты (`skipped`) и причины исключений.
`upload_too_large` после HTTP 413 до сохранения документа останавливает
автоповторы. Не снимайте блокировку вручную. Даже пустая очередь не доказывает
полноту исходной истории. Сопоставьте доступные сообщения Telegram с привязками
постов, элементами альбомов и частями комментариев. Выборочно проверьте начало
и конец диапазона, ответы, опросы и фактическую доступность вложений в VK.

## Исторический проход

Используйте те же переменные `psql`. Пустые границы означают, что для пары
ещё не зафиксирован проход. Нулевые границы допустимы для пустой истории.

```sql
SELECT historical_link_post_cutoff, historical_link_comment_cutoff
FROM post_import_pairs WHERE telegram_channel_id = :channel AND vk_group_id = :group_id;

SELECT version, state, count(*) AS records,
       min(next_attempt_at) FILTER (WHERE state = 'waiting') AS next_retry
FROM historical_link_repairs
WHERE telegram_channel_id = :channel AND vk_group_id = :group_id
GROUP BY version, state ORDER BY version, state;
```

- `previewed` — проверено в режиме просмотра, включая случаи без изменений.
  При включении `true` запись снова доступна для обработки.
- `waiting` — повтор через пять минут или позже. Сохранённый план позволяет
  сверить результат после потери ответа без слепого повторения правки.
- `done` — целевое состояние подтверждено, включая уже применённую правку.
- `unchanged` — редактирование не потребовалось.
- `conflict` — автоматический повтор остановлен. Сверьте запись, вложения
  и ответы с VK. Не удаляйте строки журнала и не сбрасывайте статус.
  Адресная правка ссылки сама по себе не закрывает исторический конфликт.

### Сколько осталось проверить

Сумма по версиям может учитывать одну запись несколько раз. Следующий
запрос повторяет отбор и приоритет версий из
[репозитория исправлений](../internal/repository/historical_link_repairs.go)
для одной пары. Выполняйте после фиксации границ. На большой истории
запрос может быть затратным. Повторите оценку после появления новых постов.

```sql
WITH published AS (
  SELECT p.*, b.historical_link_post_cutoff AS post_bound,
         b.historical_link_comment_cutoff AS comment_bound
  FROM posts p JOIN post_import_pairs b USING (telegram_channel_id, vk_group_id)
  WHERE p.telegram_channel_id = :channel AND p.vk_group_id = :group_id
    AND p.status = 'completed' AND p.vk_post_id > 0
    AND b.historical_link_post_cutoff IS NOT NULL
), candidates AS (
  SELECT vk_post_id, 0::bigint AS vk_comment_id,
         CASE WHEN text ~* '(t\.me/|telegram\.me/)' THEN 4 ELSE 1 END AS v
  FROM published
  WHERE text ~* '(t\.me/|telegram\.me/)'
     OR (id <= post_bound AND (text ~* 'tg://' OR telegram_reply_targets <> '[]'::jsonb))
  UNION ALL
  SELECT p.vk_post_id, part.value::bigint, rule.v
  FROM published p JOIN comments c ON c.post_id = p.id
  CROSS JOIN LATERAL jsonb_array_elements_text(
    CASE WHEN c.vk_comment_ids <> '[]'::jsonb THEN c.vk_comment_ids
         ELSE jsonb_build_array(c.vk_comment_id) END
  ) WITH ORDINALITY AS part(value, num)
  CROSS JOIN LATERAL (SELECT CASE
    WHEN split_part(c.telegram_header, '→ ', 2) ~ ' \(@[A-Za-z0-9_]+\)\)?$' THEN 6
    WHEN NOT starts_with(c.telegram_header, '→ ')
      AND split_part(c.telegram_header, ' → ', 1) ~ ' \(@[A-Za-z0-9_]+\)\)?$' THEN 5
    WHEN part.num = 1 AND (c.text ~* '(t\.me/|telegram\.me/)'
      OR c.telegram_reply_context ~* '(t\.me/|telegram\.me/)') THEN 4
    WHEN c.telegram_header ~ ' \(@id[0-9]+(\) \(@[A-Za-z0-9_]+\)| \(@[A-Za-z0-9_]+\)\))( → |$)' THEN 3
    WHEN c.telegram_header ~ '(^Пользователь Telegram( → |$)|→ (Пользователь|Канал) Telegram$)' THEN 2
    WHEN part.num = 1 AND p.id <= p.post_bound AND c.id <= p.comment_bound
      AND (c.text ~* 'tg://' OR c.telegram_reply_context ~* 'tg://') THEN 1
  END AS v) rule
  WHERE c.status = 'completed' AND NOT c.vk_publication_pending
    AND part.value::bigint > 0 AND rule.v IS NOT NULL
), history AS (
  SELECT * FROM historical_link_repairs
  WHERE telegram_channel_id = :channel AND vk_group_id = :group_id
), current_results AS (
  SELECT r.state, r.next_attempt_at
  FROM candidates c LEFT JOIN history r
    ON r.vk_post_id = c.vk_post_id AND r.vk_comment_id = c.vk_comment_id
   AND r.version = COALESCE((
     SELECT min(h.version) FROM history h
     WHERE h.vk_post_id = c.vk_post_id AND h.vk_comment_id = c.vk_comment_id
       AND h.version BETWEEN 1 AND 6
       AND (h.state = 'conflict' OR (h.state = 'waiting' AND h.plan IS NOT NULL))
   ), c.v)
)
SELECT count(*) AS candidates,
       count(*) FILTER (WHERE state IS NULL) AS unseen,
       count(*) FILTER (WHERE state = 'previewed') AS previewed,
       count(*) FILTER (WHERE state = 'waiting') AS waiting,
       count(*) FILTER (WHERE state = 'waiting' AND next_attempt_at <= now()) AS due,
       count(*) FILTER (WHERE state = 'conflict') AS conflicts,
       count(*) FILTER (WHERE state = 'done') AS done,
       count(*) FILTER (WHERE state = 'unchanged') AS unchanged,
       count(*) FILTER (WHERE state IS DISTINCT FROM 'done'
                          AND state IS DISTINCT FROM 'unchanged') AS remaining
FROM current_results;
```

`candidates` — объём проверки, а не число необходимых редактирований.
В режиме применения завершено `done + unchanged`. Счётчик `done` показывает
подтверждённые исправления, а не число вызовов API. В режиме просмотра
`previewed` не показывает, сколько записей изменится. Изучите также журнал
`Historical link repair dry-run`.

Для завершения просмотра не должно остаться новых кандидатов, ожиданий
и конфликтов. Для полного завершения применения проверьте `remaining = 0`
по каждой паре при зафиксированных границах и пустых основных очередях.
Проверьте также журнал по версиям на незакрытые конфликты и планы.
Нулевой `due` означает лишь отсутствие просроченных повторов. Очередь
отложенных ссылок и исключённые фото контролируйте отдельно.

## Резервное копирование

```bash
(umask 077 && set -C && docker compose exec -T postgres sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB"' > backup.sql)
```

Убедитесь, что команда завершилась успешно. Используйте новое имя для каждой копии.
Сохраните `.env` и `session/` отдельно в защищённом месте. Эти файлы
содержат данные для входа. Для восстановления остановите мигратор и запустите
только PostgreSQL с подготовленной пустой базой. Для проверки дампа используйте
отдельное окружение с другим томом и портом. Команда `up` сама по себе
не очищает существующую базу.

```bash
docker compose stop migrator &&
docker compose up -d --wait postgres &&
docker compose exec -T postgres sh -c 'exec psql -X -v ON_ERROR_STOP=1 --single-transaction -f - -U "$POSTGRES_USER" -d "$POSTGRES_DB"' < backup.sql
```

После восстановления сверьте контрольные записи, ID и операции VK, которые
могли завершиться позднее дампа. Для штатного возобновления верните исходный
ключ и сессии, затем выполните `docker compose up -d migrator`. При проверке
резервной копии не запускайте мигратор.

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
- `bash scripts/uninstall.sh` и `make clean` удаляют контейнеры с сохранением тома.
- `bash scripts/uninstall.sh --volumes` отдельно запрашивает подтверждение удаления
  тома PostgreSQL и предлагает создать дамп. Файлы проекта и сессии сохраняются.
- `make help` выводит доступные команды, включая `make test` и `make lint`.


## Восстановление одного видео существующего поста

Сначала сверяйте пост и видео через `wall.getById` и `video.get`. Укажите
проверенные ID поста, исходного сообщения с видео, строки `media` и текущего
вложения. Первый Telegram ID альбома передаётся отдельно. Запускайте
команду при остановленном фоновом миграторе через `run_migration_command`
или нативно с локальной строкой подключения.

```bash
target=(
  --channel-id TELEGRAM_CHANNEL --tg-post-id FIRST_MESSAGE
  --tg-media-id VIDEO_MESSAGE --media-id MEDIA_ROW --vk-post-id VK_POST
  --wall-video videoOWNER_ID_VIDEO_ID
)
run_migration_command restore-wall-video "${target[@]}" --adopt
```

`--adopt` проверяет уже установленное рабочее видео и сохраняет его ID в
PostgreSQL. Для загрузки замены передайте `--local-file` вместо `--adopt`.
Путь должен быть доступен процессу мигратора. При контейнерном запуске
подключите файл отдельным монтированием только для чтения.

Если `video.get` пропускает старый объект, `--confirm-missing` разрешает
замену только после независимой проверки администратором. Ошибки доступа,
авторизации, CAPTCHA и статус обработки останавливают замену. При обрыве
повторяйте исходную команду с теми же ID. Она проверит сохранённую
резервацию и фактическую позицию на стене. При неизвестном результате
резервации без ID требуется ручная сверка. Если VK скрывает ID или позицию
старого вложения, команда останавливается до возможности подтвердить
снимок поста.

## Ручное подтверждение воспроизведения перед публикацией

Если VK возвращает точный объект видео, но мигратор сообщает
`VK returned no evidence of video playback`, откройте видео в VK и убедитесь,
что воспроизводится именно этот ролик. При остановленном фоновом переносе
передайте внутренние ID поста и его медиа, а также ссылку на вложение
в формате `video<owner_id>_<video_id>`. Ключ доступа в аргументе не нужен.

```bash
run_migration_command confirm-wall-video-playback \
  --post-id POST_ID --media-id MEDIA_ID --video=videoOWNER_ID_VIDEO_ID --played
```

Команда выполняет `video.get` с сохранённой квитанцией и записывает в
PostgreSQL отпечаток этой квитанции. При необходимости добавляется один
столбец. Команда не выполняет публикацию, загрузку или подключение к Telegram.
Подтверждение относится к этой строке медиа данного поста и перестаёт
действовать после смены квитанции, включая изменение ключа доступа.

Перед публикацией мигратор снова сверяет точный ID видео в VK. Подтверждение
помогает только при отсутствии сигнала воспроизведения. Удаление, ограничение
доступа, обработка, неподтверждённый ID и ошибка API блокируют публикацию.
Штатный запуск после подтверждения использует сохранённые вложения и GUID.
Действующий cooldown сохраняется.
