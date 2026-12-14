# Поиск Spotlight

Рутина `spotlight`. Это не shell и не `curl`. На Mac она вызывает `mdfind` и `mdls`. Результат только в ответе этого вызова. Агент его не сохраняет.

Нужно ровно одно из полей: `query`, `name`, `path`.

- `query` — запрос Spotlight, как его принимает `mdfind`. Пример: `kind:movie`.
- `name` — часть имени файла. Вместе с `query` нельзя.
- `path` — метаданные одного файла или каталога, без поиска. Можно с `~`.
- `onlyin` — каталог, внутри которого искать. С `path` нельзя. Можно с `~`. Папка `config` и пути из `restricted` — `path is restricted`, поиска нет. `folder_allow` true — поиск без `path` требует непустой `onlyin` внутри `allow_dirs`. Пустой — `onlyin is required`, `mdfind` не запускается. Чужой каталог — `path is not allowed`. `path` проверяется так же. Точный список — поле `allow_dirs` в `context` и ресурс `goagent://folders`. Путь не угадывай.
- `interpret` — `true` только вместе с `query`: обычная фраза, не язык запросов.
- `limit` — сколько путей вернуть. По умолчанию 20, максимум 30.
- `fields` — какие поля оставить у файла: `path`, `name`, `kind`, `content_type`, `size`, `created`, `modified`, `title`, `authors`, `duration_sec`, `pixel_width`, `pixel_height`, `codecs`. Без `fields` — все. Неизвестное имя — ошибка, поиска нет.

Ответ — JSON. `found` — сколько путей Spotlight отдал до обрезки, `count` — сколько лежит в `items`. `truncated` значит, что список короче полного. У файла есть `path`, `name`, `kind`, `content_type`, `size`, `created`, `modified`. Если Spotlight знает, будут `title`, `authors`, `duration_sec`, `pixel_width`, `pixel_height`, `codecs`.

Пустой `items` и `status` равный `ok` — ничего не найдено. Это не ошибка. Путь из `items` можно передать в `file` или другую рутину. Повторно тот же ответ не хранится: нужен новый вызов.

Строка, которая начинается с `-`, отклоняется: иначе её можно принять за флаг `mdfind`.
