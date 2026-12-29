package main

// preToolUseLong — справка pre-tool-use: какие проверки идут перед вызовом
// инструмента, что каждая отклоняет и почему. Карточки инструментов агентов
// собираются из справки, так агент видит причину отказа до вызова
const preToolUseLong = `Проверки перед вызовом инструмента (PreToolUse). Отказ проверки движка — код 2,
причина и подсказка — в stderr, их читает модель. Проверку включает ключ
tools.<имя>.enabled в config.yaml. Без ключа включены git_guard,
rsync_guard, grep_guard, pgrep_ancestors, webfetch_effort,
wide_search_hint, master_cap и understand_check, остальные выключены.

Отказывают:
  kill_guard (Bash, Monitor) — kill, pkill, killall, killall5, цель которых до
    запуска не проверить (PID из переменной или $(…), цели через xargs,
    скрипт из ввода, имя команды из $(…)), и сигнал, который заденет
    сессию или систему: PID 1, kill -1 (все процессы пользователя), kill 0 и
    группа процессов, предки хука (claude, оболочка, терминал), процессы, на
    которых держится сессия пользователя (systemd, dbus, kwin и подобные),
    pkill -f с шаблоном, совпадающим с текстом своей же команды. Команда,
    которую не разобрать, — тоже отказ. $! и переменная, которой та же
    команда присвоила $! или литерал, проверяются как написанные прямо.
  rm_guard (Bash, Monitor) — rm и rmdir, на которых Claude Code сам остановит
    команду запросом пользователю, который не снимается и в bypassPermissions:
    путь из возможно пустой переменной, относительный глоб после cd. И
    удаление рабочей папки самой оболочки. Отказ даёт переписанную форму.
  write_guard (Bash, Monitor) — запись файла через here-doc, тело которого
    Claude Code примет за rm по пустой переменной и остановит тем же запросом.
  rsync_guard (Bash, Monitor) — rsync с --delete, --del или --delete-*, если
    назначение раскрывается при запуске (переменная, подстановка): пустое
    значение удалит не то. "${R:?}" и литеральный путь проходят.
  grep_guard (Bash, Monitor) — grep или egrep, у которого сумма верхних пределов
    повторов в шаблоне от 400 ({0,1500}, \{0,1500\}): занимает гигабайты.
    Взамен rg, по транскрипту — tl. grep -P, grep -F, rg и повтор короче
    проходят.
  git_guard (Bash, Monitor) — суб-агентам, не основной сессии: git-команды,
    которые стирают незакоммиченную работу или меняют запушенное и общее:
    reset --hard, restore, checkout и switch с потерей правок, clean, stash,
    rm без --cached, reflog expire, force-push, удаление ветки на remote.
    В своём linked worktree и во временном каталоге суб-агенту можно то, что
    меняет только это дерево. Основная сессия делает такое по «да» пользователя.
  model_guard (Agent, Bash, Monitor) — модель не из ~/.config/models/approved:
    model у Agent; --model, --fallback-model, --settings, --agents и
    переменные вроде ANTHROPIC_MODEL у claude; --model, -m и -c у codex;
    --model и -m у opencode.
    Agent с моделью вне списка проходит, если пользователь назвал её для
    задачи: строка «Тикет: ПРОЕКТ/SLUG» в prompt и допуск в открытом тикете
    (tk model). Пропуск пишется в лог.
  jira_style (Bash) — curl с комментарием в Jira, текст которого написан мимо
    скилла write-as-user: длинное тире, markdown, типографские кавычки, оборот
    «X, а не Y», приветствие, число прописью.
  jira_create (Bash, Monitor) — задача Jira, созданная прямым запросом curl
    (POST /issue или /issue/bulk): сам, через функцию или в скрипте, который
    команда пишет или запускает. Отказ называет замену: jira-new ТЕЛО.json,
    она создаёт задачу после проверки черновика. Комментарии, статусы, связи,
    правки и чтение задач и tk transfer проходят.
  master_cap (Agent) — суб-агент сверх общего предела бойцов и суб-агентов
    мастера (~/.config/worker/master-cap, без файла — 4): решает worker
    cap-check по CLAUDE_PID запроса, текст отказа — его. Спрашивается только
    для вызова, который остальные проверки пропустили. Сбой проверки (нет
    worker, иной код, 8 с без ответа) вызов не останавливает: предупреждение
    модели в additionalContext.

Не отказывает:
  pgrep_ancestors (Bash, Monitor) — дописывает -A к pgrep -f (подмена входа
    в stdout): иначе pgrep находит оболочку своей же команды, и цикл «ждать,
    пока процесс кончится» не кончается.
  webfetch_effort (Agent) — дописывает effort high в вызов Agent с
    subagent_type web-fetch без своего effort (подмена входа в stdout):
    встроенный web-fetch иначе работает на medium. Явное усилие и другие
    агенты не трогает.
  wide_search_hint (Bash, Monitor) — подсказка модели (additionalContext в
    stdout), вызов не прерывается: grep -r, rg, find, du, ls -R по ~, ~/.cache,
    ~/.cache/claude-tmp (и claude-1000 — все scratchpad), ~/git, ~/work,
    ~/.local/state (и worker), ~/.claude/projects, ~/.claude/improve/runs,
    папкам записей Codex (~/.config/akit/codex-roots без шаблонов, без файла —
    ~/.codex/sessions) или их предку (путь и вызов без пути — от cwd после
    cd и pushd, $HOME — домой) фризят диск; так же glob и rglob по всем
    транскриптам в скрипте Python внутри команды; взамен git grep, tl, plocate
    или путь уже.
    Подсказка — раз за сессию, суб-агенту — раз за его работу.

Отдельной подкомандой, своей строкой хука в settings.json:
  understand-check (ключ understand_check; SendMessage, Edit, Write, Bash) —
    судья без контекста беседы сверяет письмо другой сессии и правку
    инструкций с репликой пользователя. Расхождение — отказ один раз (JSON
    permissionDecision deny в stdout); тот же вызов повтором проходит.
    Суб-агентов не проверяет.`
