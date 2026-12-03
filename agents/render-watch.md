# Наблюдение за рендером

Инструмент `render-watch`. Аргументов нет. Ответ: идёт ли рендер (`IsRenderingInProgress` моста `davinci-resolve`).

`render_watch`, `render_dir`, `render_handbrake_preset` и `render_upload_remote` — в config.json. `render_watch` выключен — очередь не читается и цепочка не ставится. Вызов инструмента только отвечает.

Сессия открывается, когда `IsRenderingInProgress` впервые истинно. Пока оно истинно или в `GetRenderJobList` есть живое задание, цепочка не стартует. Живые `JobStatus`: `Ready`, `Rendering`, `Ready for background render`, `Ready to remotely render`. Конечные: `Complete`, `Failed`, `Cancelled`, `Background Render Cancelled`, `Remote Render Cancelled`. `GetRenderJobStatus` даёт тот же `JobStatus`.

Путь файла — `TargetDir` и `OutputFilename` задания. Несколько имён в `OutputFilename` входят все, в порядке задания. Каталог на диске не читается. Берётся путь внутри `render_dir`, включая подпапки. Пропуск: имя с точкой в начале, включая `.DS_Store`, выход HandBrake `имя.hb.mp4`, суффиксы `.part` и `.download`.

Файл готов, когда размер больше нуля и два опроса подряд совпали. Растущий файл сессию не закрывает.

Все замеченные задания `Complete` — одна цепочка, порядок очереди. `Failed`, `Cancelled`, пустой статус и пропавшее задание — уведомление «рендер остановился», цепочки нет.

`render_handbrake_preset` добавляет шаг кодирования. `render_upload_remote` при пресете — выгрузка сжатого файла, без пресета — шаг `file` `upload` сырого файла. Оба пустые — уведомление без цепочки. Повтор того же файла не уведомляет и не ставит цепочку.
