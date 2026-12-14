# Кадр

Рутина `look`. Это не shell. На Mac она читает один локальный кадр и возвращает мету. Пиксели в ответ не входят. Результат только в ответе этого вызова. Агент его не сохраняет.

`path` — картинка или ролик. Можно с `~`. Папка `config` и пути из `restricted` — `path is restricted`, рутина не запускается. `folder_allow` true — путь должен лежать в `allow_dirs`. Чужой путь — `path is not allowed`. Точный список — поле `allow_dirs` в `context` и ресурс `goagent://folders`. Путь не угадывай. Пустой `path` — `path is required`. Каталог — `path is a directory`. Нет файла — `no such file or directory`.

`reference` — второй файл для сравнения. Проверяется так же, как `path`. Нет файла — ошибка начинается с `reference:`.

`parts` — какие блоки считать: `scene`, `text`, `faces`, `color`, `quality`, `compare`. Поле опущено или пустое — первые пять. `compare` добавляется само, когда `reference` задан и `parts` пустой. Явный список без `compare` сравнение не считает. Неизвестное имя — `unknown part`, разбора нет. `compare` без `reference` — `reference is required`.

`at` — секунды кадра у ролика. Отрицательное — `at is negative`. У картинки поле не используется.

`samples` — от 2 до 8 кадров ролика. В ответе яркость и `motion`: насколько соседние кадры отличаются, от 0 до 64. Смена яркости входит в `motion`. `changed` true, когда `motion` не меньше 8. Больше 8 обрезается до 8. Меньше 2 — `samples must be from 2 to 8`. У картинки поле не считается.

`span` — `frame` или `clip`. Поле опущено — `frame`. `frame` считает VMAF по одному кадру. `clip` считает VMAF по всему ролику и может идти долго. Неизвестное — `unknown span`. У картинки в ответе всегда `frame`.

Ответ — JSON. `kind` — `image` или `video`. `width` и `height` — размер кадра. `analyzed_width` и `analyzed_height` — размер, на котором считались цифры: длинная сторона не больше 1280. `ext` — расширение. У ролика есть `at` и `duration`.

`scene` — до пяти меток, у каждой `label` и `confidence`.

`text` — до 15 строк с кадра. `codes` — до пяти значений штрихкодов.

`faces` — сколько лиц, в том числе 0. `people` — сколько людей. `face_boxes` — до восьми рамок, `x`, `y`, `w`, `h` от 0 до 1, ноль в левом верхнем углу. `skin_rgb` — средний цвет самого большого лица.

`color`: `mean_rgb` три числа 0–255, `luma` яркость Rec.709, `shadow_clip` и `highlight_clip` доля пикселей в тенях и светах, `saturation` 0–1, `warmth` — красный минус синий.

`quality`: `sharpness`, `noise`, `contrast`, `black`, `percentiles` с `y`, `r`, `g`, `b` (1%, 50%, 99%), `bars` поля `top`, `bottom`, `left`, `right` в пикселях исходного кадра.

`compare` есть только вместе с `reference`. `psnr` и `ssim` считаются по яркости одного кадра (`at` у ролика). Совпадающий кадр: `psnr` 100, `ssim` 1. `vmaf` — оценка libvmaf, модель ffmpeg по умолчанию. У `span` `frame` это тот же уменьшенный кадр, у `clip` — весь ролик. Нет фильтра ffmpeg — `vmaf_error` равен `ffmpeg libvmaf is not available`, `psnr` и `ssim` остаются. Сбой расчёта — `vmaf_error` начинается с `vmaf failed`. Кадр для VMAF не записался — `frame was not written`. Долгий расчёт — `vmaf timed out`.

`grade` внутри `compare` описывает, как цвет `path` уехал от `reference`. Это не узлы DaVinci. `offset` — среднее `path` минус среднее `reference`, три числа по каналам RGB. `gain` — отношение разброса, три числа; у ровного канала без разброса `gain` равен 1. `delta_e` — CIEDE2000 средних цветов. `skin_delta_e` есть, когда лицо найдено на обоих кадрах. `residual` — на сколько уровней гистограмма `path` всё ещё отличается после этого сдвига и контраста. `residual` больше 3 — `linear` false: первичной коррекции мало, осталась кривая, квалификатор, окно или срезанные света.

`vision_error` — Vision не ответил, цифры кадра при этом есть. `truncated` — ответ укорочен, чтобы влез в предел.

На Linux рутина отвечает `look is only available on macOS`. Нет `swiftc` — `swiftc is not available`. Битый файл — `cannot read frame`.
