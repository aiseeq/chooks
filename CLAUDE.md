<!-- lex: собран из ~/.claude/codex/manifest/git-chooks-CLAUDE.md.yaml. Правь фрагменты в ~/.claude/codex/frag и запусти `lex build --codex ~/.claude/codex`; правку прямо в этом файле перенеси во фрагменты: `lex absorb --codex ~/.claude/codex <этот файл>` -->
# chooks

- Репозиторий публичный: до правки прочти в скилле `dev-process` файл `git.md`, «Публичный репозиторий».
- `graft install` сразу меняет хуки во всех сессиях. Баг хука чини и устанавливай без вопроса, другую правку хука вноси и устанавливай по «да» пользователя на этот хук.
- До новой проверки в хуке прочти в скилле `instructions` файл `mechanisms.md`. Суждение о коде оставь модели и ревью: запрет слова или паттерна вроде `||` отклонит и верный код.
- Пропуск сторожа (`kill_guard`, `model_guard` и подобных) чини, когда приложена живая команда агента (`tl <сессия>:<строка>`), а не проба сторожа. Форма без неё — не тикет и не замечание ревью.
- `understand-bench` и `claim-check-bench` запускай через `graft exec --heavy --`. Каждый судья — отдельный процесс модели, поэтому `--jobs` выбирай по загрузке машины (`busy`).
- Уведомление (`notifier`, события Stop и Notification) берёт данные из stdin (`background_tasks`, `session_crons`, `notification_type`): транскрипт в сотни МБ не прочесть за срок хука. Хуку, которому нужны записи хода, читай хвост через `internal/tailscan`.
- Если уведомление не пришло, ищи причину в `~/.claude/logs/chooks.log`: строки `alert muted` и `alert allowed`, поле `reason`. Уведомление о фоновой задаче бывает в транскрипте записью трёх видов, проверь все: `user`, `attachment` с `commandMode: task-notification` и `queue-operation`.
