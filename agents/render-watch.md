# Наблюдение за рендером

Инструмент `render-watch`. Аргументов нет. Ответ: идёт ли рендер (`IsRenderingInProgress` моста `davinci-resolve`).

`render_watch`, `render_dir`, `render_handbrake_preset` и `render_upload_remote` — в config.json. `render_watch` выключен — очередь не читается. Вызов инструмента только отвечает. Цепочку наблюдение не ставит.

Сессия открывается, когда `IsRenderingInProgress` впервые истинно. Пока оно истинно или в `GetRenderJobList` есть живое задание, уведомление не пишется. Живые `JobStatus`: `Ready`, `Rendering`, `Ready for background render`, `Ready to remotely render`. Конечные: `Complete`, `Failed`, `Cancelled`, `Background Render Cancelled`, `Remote Render Cancelled`. `GetRenderJobStatus` даёт тот же `JobStatus`.

Путь файла — `TargetDir` и `OutputFilename` задания. Несколько имён в `OutputFilename` входят все, в порядке задания. Берётся путь внутри `render_dir`, включая подпапки. `OutputFilename` с хвостом `and more` путём не считается: это файлы прямо в `TargetDir`, изменённые в этой сессии. Пропуск: имя с точкой в начале, включая `.DS_Store`, выход HandBrake `имя.hb.mp4`, суффиксы `.part` и `.download`. Размер файла сессию не держит.

Все замеченные задания `Complete` — уведомление «рендер закончился». `Failed`, `Cancelled`, пустой статус и пропавшее задание — уведомление «ошибка рендера». Если среди заданий есть `Complete` с путём, у уведомления `widget` `encode` и список `files`.

Запуск по этому списку берёт пресет и папку на Диске из вызова. `render_handbrake_preset` и `render_upload_remote` только подставляются как значения по умолчанию. Пустой пресет берёт готовые файлы как есть. Заданный пресет ставит шаг кодирования. Папка на Диске после этого ставит выгрузку. Пустая папка выгрузку не ставит. Повтор того же файла уведомление не пишет.
