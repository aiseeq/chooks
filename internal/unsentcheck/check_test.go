package unsentcheck

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/tailscan"
)

// Ответы сухого прогона work-admin 29.10 (hits.txt), остановленные бы им
func TestClaim_DryRunStops(t *testing.T) {
	stops := []string{
		// 26.10, админ ~/work, четырежды
		"**Ещё не отправлено:** ответ Пете про шаблоны, текст выше.",
		"**Ещё не отправлено:** ⏎ - Пете ответ про шаблоны;",
		// 27.10
		"- **Оля.** Ответ ей ты ещё не отправил, текст выше.",
		// 29.10, Ане
		"Ещё не отправлен ответ Ане в чат «Клиент - задачи», текст выше без изменений.",
		"Ответ Ане ещё не отправлен, текст в моём прошлом сообщении.",
		// Формы, названные в описании пользователю
		"Черновик Оле ещё не ушёл.",
		"Текст для Вани не ушло",
		// 06.11, заголовок списка в кавычках (сухой прогон 11.11)
		"«Ещё не отправлено»: только эти 2 текста.",
		// первое лицо (ревизия хуков 11.11, тикет hooks-review-1111)
		"Ответ Маше пока не отправил.",
		"Черновик Оле я ещё не отправила, жду твоего «да».",
		// 08.12 work-admin (tl 67559100:751, :974): обратный порядок слов,
		// между отрицанием и существительным другие слова
		"Не отправлен только текст Марии про логин Яны.",
		"не отправлен пока ответ",
		"Не отправлено сообщение Марии про логин.",
		"Пока не ушёл только черновик Оле.",
	}
	for _, answer := range stops {
		if Claim(answer) == "" {
			t.Errorf("фраза не найдена: %q", answer)
		}
	}
}

// Устаревшие «не отправлено» work-admin 10.11 без reddy history в ходе
// (пользователь 10.11 12:17: «"Ещё ждёт твоей отправки черновик" - правда?»)
func TestClaim_WaitForms(t *testing.T) {
	stops := []string{
		"Черновик Алине про DNS-запись выше всё ещё ждёт отправки.",
		"Черновик Алине про DNS-запись по-прежнему ждёт отправки в чате заказчика.",
		"Ещё ждёт твоей отправки черновик",
		"Текст выше ожидает отправки.",
		"На 13:56 ты его ещё не отправлял.",
		"На 15:33 ты ему ещё не отправлял.",
		"Ты ей не отправляла.",
	}
	for _, answer := range stops {
		if Claim(answer) == "" {
			t.Errorf("фраза не найдена: %q", answer)
		}
	}
}

func TestClaim_FalseStops(t *testing.T) {
	// 24.10 у лида: описание механизма, полная форма причастия — не статус
	if got := Claim("Набранный, но не отправленный текст защищён этими 10 минутами без ввода."); got != "" {
		t.Errorf("описание механизма принято за статус: %q", got)
	}
	for _, answer := range []string{"Я дважды написал «ждёт отправки», ни разу не открыв чат.", "Хук не узнаёт фразы «ты не отправлял».",
		// 11.11 work-admin и chooks-master: форма в середине цитаты
		"Риск он назвал сам: «ждёт отправки» сработает и на системную очередь, например «письмо ждёт отправки по расписанию».",
		`Пример: "письмо в Gmail ждёт отправки по расписанию".`,
		"Цитата «слово «черновик» ждёт отправки» вложена.", "Список не отправленных черновиков пуст.", "Счёт ещё не отправлен провайдеру.", "Ответ Ане отправлен в 10:05.",
		// ревизия хуков 11.11 (тикет hooks-review-1111): технический вывод и
		// фраза в коде — не текст человеку
		"Сообщение об ошибке не ушло в stderr.", "Текст коммита не отправлен в origin.",
		"Код graft оно не покрывает, поэтому задание graft-master я не отправил.",
		// пример формы в кавычках — разбор механизма (ложная остановка 11.11 12:53)
		"Теперь он ловит «Ответ Маше пока не отправил».",
		"Хук ловит `ответ не отправлен` в любом месте.", "Пример: `ты ещё не отправил` — форма claim.",
		// обратный порядок: существительное в другом предложении, далеко или в цитате
		"Счёт не отправлен. Ответ Ане ушёл в 10:05.",
		"Не отправлен счёт провайдеру за ноябрь и декабрь по договору поставки от первого числа, а ответ Ане ушёл.",
		"Хук пропустил «Не отправлен только текст Марии».", "Письма не ушли: провайдер ответил в 10:05.",
		"Не отправлен в origin текст коммита.",
		"Запрос не отправлен, поэтому ответа нет.",
		"Письмо не ушло, но сообщение об ошибке в логе есть.",
		"Пакет не ушёл в сеть, ответ пинга пустой.",
		"Проверил, не отправлен ли ответ Ане дважды: нет, один раз."} {
		if got := Claim(answer); got != "" {
			t.Errorf("%q: найдено %q", answer, got)
		}
	}
	// glint 27.10: «ответ не отправлен» про письмо сессии. Регэксп его не
	// отличает: агент получает подсказку и заканчивает ход как есть
	if Claim("Сообщение пришло от proj, но сессии с таким именем нет, так что ответ не отправлен.") == "" {
		t.Error("ожидалась находка: регэксп не различает адресата")
	}
}

const (
	human      = `{"type":"user","uuid":"u1","timestamp":"2026-10-29T10:00:00Z","origin":{"kind":"human"},"message":{"content":"что с ответом Ане?"}}`
	peer       = `{"type":"attachment","uuid":"a1","timestamp":"2026-10-29T10:00:00Z","attachment":{"type":"queued_command","prompt":"письмо сессии","origin":{"kind":"peer"}}}`
	history    = `{"type":"assistant","uuid":"m1","timestamp":"2026-10-29T10:01:00Z","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"reddy history 'Клиент - задачи' | tail -20"}}]}}`
	otherBash  = `{"type":"assistant","uuid":"m2","timestamp":"2026-10-29T10:02:00Z","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"reddy unread"}}]}}`
	toolResult = `{"type":"user","uuid":"r2","timestamp":"2026-10-29T10:02:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"history пуста"}]}}`
	notice     = `{"type":"user","uuid":"n1","timestamp":"2026-10-29T10:03:00Z","origin":{"kind":"task-notification"},"message":{"content":"<task-notification>…"}}`
	// Запрос claude -p и SDK пишется без origin
	program = `{"type":"user","uuid":"p1","timestamp":"2026-10-29T10:00:00Z","entrypoint":"sdk-cli","message":{"content":"что с ответом?"}}`
	// Правка тикета, где слова reddy и history — текст, а не вызов
	ticketEdit = `{"type":"assistant","uuid":"m3","timestamp":"2026-10-29T10:02:00Z","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"t3","name":"Bash","input":{"command":"cat >> docs/tasks/t.md <<'EOF'\n- ход без reddy history — блок\nEOF"}}]}}`
)

func TestChatCall(t *testing.T) {
	calls := []string{
		// Формы из транскриптов за 7 дней (независимая проверка 29.10)
		"R=/home/u/work/reddy/bin/reddy; $R history 2783119 --since '2026-10-29'",
		`R="/home/u/work/reddy/bin/reddy" && "${R}" history Оля`,
		"which reddy && timeout 60 reddy history Оля",
		"for c in 1 2; do reddy history $c; done",
		`"$HOME/bin/reddy" history Оля`,
		"for c in 1 2; do ./bin/reddy history $c; done",
		"cd ~/work\nreddy history Оля | tail",
		`R=/home/u/work/reddy/bin/reddy; f(){ $R history $1 --since "$2"; }; f 1 2`,
		"reddy history 'Клиент - задачи'",
		"reddy history --since 1d Оля | tail -20",
		"cd ~ && reddy history Оля",
		"reddy --json history Оля",
		"/home/u/bin/reddy history Оля",
		`echo "$(reddy history Оля)"`,
	}
	for _, command := range calls {
		if !chatCall(command, false) {
			t.Errorf("вызов не узнан: %q", command)
		}
	}
	texts := []string{
		"reddy unread",
		"sub 'reddy history' 'x' check.go",
		"cat >> t.md <<'EOF'\nход без reddy history — блок\nEOF",
		`claude -p "Сначала выполни Bash: reddy history Оля"`,
		"git commit -m 'unsent-check: reddy history в ходе'",
		"R=/home/u/work/reddy/bin/reddy; $R chats; echo history",
		"R=/home/u/work/reddy/bin/reddy; $RX history",
		// Строка heredoc с примером вызова в правке теста
		"sub <<'EOF'\ncalls := []string{\n\t\"reddy history 'Клиент - задачи'\",\n}\nEOF",
	}
	for _, command := range texts {
		if chatCall(command, false) {
			t.Errorf("текст принят за вызов: %q", command)
		}
	}
}

// --offline читает кэш без сети: не свежая проверка чата
func TestChatCallOffline(t *testing.T) {
	for _, command := range []string{
		"reddy history --offline Оля --since 1d",
		"reddy history -offline Оля --since 1d",
		"reddy history Оля --since 1d --offline",
		"reddy history --json Оля -offline --since 1d",
		"reddy history Оля --offline=true --since 1d",
		"reddy history Оля -offline=1 --since 1d",
		"R=/home/u/work/reddy/bin/reddy; $R history 1 --since 1d --offline",
		"for c in 1 2; do reddy history $c --offline --since 1d; done",
		"reddy history Оля --offline=false --offline --since 1d",
		"reddy history Оля --offline=мусор --since 1d",
		"bash -c 'reddy history Оля --offline'",
		// Порядок флагов случая c80db480:2729
		"reddy history 1851664 --since 1d --json --offline",
		"reddy history Оля --since=1d --offline",
		"reddy history --offline --since 1d -- Оля",
	} {
		if chatCall(command, false) {
			t.Errorf("чтение кэша принято за проверку чата: %q", command)
		}
	}
	for _, command := range []string{
		"reddy history Оля --since 1d",
		"reddy history Оля --offline=false --since 1d",
		"reddy history -offline=0 Оля --since 1d",
		"reddy history Оля --offline --offline=false --since 1d",
		"reddy history --offline Оля --since 1d; reddy history Оля --since 1d",
		"reddy history Оля --since 1d; reddy history Оля --offline --since 1d",
		"reddy history Оля --since --offline",
		"reddy history offline --since 1d",
		"reddy history --since 1d -- --offline",
		"reddy history Оля --since 1d | grep -- --offline",
	} {
		if !chatCall(command, false) {
			t.Errorf("вызов не узнан: %q", command)
		}
	}
}

func TestChatCallShellcmd(t *testing.T) {
	for _, command := range []string{"bash -c 'reddy history chat'", "graft exec -- reddy history chat"} {
		if !chatCall(command, false) {
			t.Errorf("вызов во вложенной команде не узнан: %q", command)
		}
	}
}

func TestChatCallMalformedShellIsNotCall(t *testing.T) {
	if chatCall(")", false) {
		t.Fatal("ошибка разбора оболочки не должна считаться вызовом")
	}
}

// Битый скрипт sh -c падает сам, внешние вызовы bash выполняет
func TestChatCallBesideMalformedNestedScript(t *testing.T) {
	if !chatCall(`reddy history Оля; sh -c 'echo "x'`, false) {
		t.Fatal("вызов рядом с битым вложенным скриптом не узнан")
	}
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun_CompletedTurnBeforeTaskNotification(t *testing.T) {
	const duration = `{"type":"system","subtype":"turn_duration","timestamp":"2026-11-17T13:07:39Z","durationMs":1000}`
	const midTurnNotice = `{"type":"attachment","timestamp":"2026-11-17T13:31:41Z","attachment":{"type":"queued_command","commandMode":"task-notification","prompt":"<task-notification>completed</task-notification>"}}`
	const queue = `{"type":"queue-operation","operation":"dequeue","timestamp":"2026-11-17T13:31:41Z"}`
	const answer = "**Ещё не отправлено** (чат проверил в 14:07): ответ Екатерине."
	for _, tc := range []struct {
		name  string
		lines []string
		block bool
	}{
		{"прошлый ход закончился до уведомления", []string{human, history, duration, queue, midTurnNotice, otherBash}, true},
		{"уведомление посреди хода не отменяет чтение", []string{human, duration, history, queue, midTurnNotice, otherBash}, false},
		{"чтение после уведомления", []string{human, history, duration, queue, midTurnNotice, history}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runErr(Event{TranscriptPath: writeTranscript(t, tc.lines...), LastMessage: answer})
			if err != nil || got.Block != tc.block {
				t.Fatalf("Run = %+v, %v; block = %v", got, err, tc.block)
			}
		})
	}
}

func TestRun_ChatReopenedAfterTaskNotification(t *testing.T) {
	const duration = `{"type":"system","subtype":"turn_duration","timestamp":"2026-11-17T13:00:00Z"}`
	const task = `{"type":"attachment","timestamp":"2026-11-17T13:01:00Z","attachment":{"type":"queued_command","commandMode":"task-notification","prompt":"<task-notification>completed</task-notification>"}}`
	for _, tc := range []struct {
		name, command, answer string
	}{
		{"563ef580:2841", `D='текст'; printf '%s' "$D" | chooks style -; /home/aisee/work/reddy/bin/reddy history 2783119 --since 2026-11-17T13:20 --json | jq -r '.messages[]'`, "**Ещё не отправлено** (чат проверил в 13:27): Марии."},
		{"563ef580:3127", `D='текст'; printf '%s' "$D" | chooks style -; /home/aisee/work/reddy/bin/reddy history 2783119 --since 2026-11-17T14:00 --json | jq -r '.messages[]'`, "**Ещё не отправлено** (чат проверил в 14:07): Екатерине."},
		{"6ee9fbf1:668", `DRAFT='текст'; printf '%s' "$DRAFT" | chooks style -; /home/aisee/work/reddy/bin/reddy history 3019008 --since 2026-11-18T11:30 --json | jq -r '.messages[]'`, "**Ещё не отправлено:** только ответ Мойсиевичу выше."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, err := json.Marshal(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			call := `{"type":"assistant","timestamp":"2026-11-17T13:02:00Z","message":{"content":[{"type":"tool_use","id":"t3","name":"Bash","input":{"command":` + string(command) + `}}]}}`
			got, err := runErr(Event{TranscriptPath: writeTranscript(t, human, history, duration, task, call), LastMessage: tc.answer})
			if err != nil || got.Block || got.Claim == "" {
				t.Fatalf("Run = %+v, %v; ожидалась найденная фраза и пропуск после чтения", got, err)
			}
		})
	}
}

func TestRun_HistoryCallVariantsInTurn(t *testing.T) {
	const answer = "Ещё не отправлено: ответ Оле."
	for _, tc := range []struct {
		name    string
		command string
		block   bool
	}{
		{"путь reddy через переменную", `R=/home/aisee/work/reddy/bin/reddy; $R history 2783119 --since review --json`, false},
		{"путь через переменную в цикле", `R=/home/aisee/work/reddy/bin/reddy; for id in 2783119 1851664; do $R history $id --since review --json; done`, false},
		{"путь reddy в цикле", `for id in 2783119 1851664; do /home/aisee/work/reddy/bin/reddy history $id; done`, false},
		{"только кэш (c80db480:2770)", `R=/home/aisee/work/reddy/bin/reddy; $R history 1851664 --since review --json --offline`, true},
		{"кэш и обычный вызов", `R=/home/aisee/work/reddy/bin/reddy; $R history 2783119 --since review --json; $R history 2783119 --since review --offline`, false},
		{"offline=false", `reddy history 2783119 --since review --offline=false`, false},
		{"без history", `R=/home/aisee/work/reddy/bin/reddy; $R unread`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, err := json.Marshal(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			call := `{"type":"assistant","timestamp":"2026-11-19T11:45:52Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":` + string(command) + `}}]}}`
			got, err := runErr(Event{TranscriptPath: writeTranscript(t, human, call), LastMessage: answer})
			if err != nil || got.Block != tc.block {
				t.Fatalf("Run = %+v, %v; block = %v", got, err, tc.block)
			}
		})
	}
}

func TestRun(t *testing.T) {
	const answer = "Ответ Ане ещё не отправлен, текст выше."
	const turnDuration = `{"type":"system","subtype":"turn_duration","timestamp":"2026-10-29T10:01:00Z"}`
	cases := []struct {
		name      string
		event     Event
		lines     []string
		wantBlock bool
		wantSkip  string
	}{
		{name: "чат открыт в ходе", event: Event{LastMessage: answer}, lines: []string{human, history, otherBash, toolResult, notice}},
		{name: "чат не открыт", event: Event{LastMessage: answer}, lines: []string{human, otherBash, toolResult, notice}, wantBlock: true},
		{name: "чат открыт в прошлом ходе", event: Event{LastMessage: answer}, lines: []string{history, human, otherBash}, wantBlock: true},
		{name: "письмо посреди хода не отменяет чтение", event: Event{LastMessage: answer}, lines: []string{human, history, peer, otherBash}},
		{name: "письмо после конца хода начинает ход", event: Event{LastMessage: answer}, lines: []string{human, history, turnDuration, peer, otherBash}, wantBlock: true},
		{name: "начала хода нет", event: Event{LastMessage: answer}, lines: []string{history, otherBash}},
		{name: "запрос программы начинает ход", event: Event{LastMessage: answer}, lines: []string{program, history, program, otherBash}, wantBlock: true},
		{name: "чат открыт в ходе программы", event: Event{LastMessage: answer}, lines: []string{program, history, otherBash}},
		{name: "reddy history в тексте правки", event: Event{LastMessage: answer}, lines: []string{human, ticketEdit}, wantBlock: true},
		{name: "фразы нет", event: Event{LastMessage: "Ответ Ане отправлен."}, lines: []string{human}},
		{name: "повторный Stop", event: Event{LastMessage: answer, StopHookActive: true}, lines: []string{human}, wantSkip: "stop hook active"},
		{name: "субагент", event: Event{LastMessage: answer, AgentID: "a1"}, lines: []string{human}, wantSkip: "subagent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.event.TranscriptPath = writeTranscript(t, tc.lines...)
			got, err := runErr(tc.event)
			if err != nil {
				t.Fatal(err)
			}
			if got.Block != tc.wantBlock || got.Skip != tc.wantSkip {
				t.Fatalf("Block = %v, Skip = %q; want %v, %q", got.Block, got.Skip, tc.wantBlock, tc.wantSkip)
			}
			if got.Block && !strings.Contains(got.Reason, "reddy history") {
				t.Errorf("подсказка без reddy history: %q", got.Reason)
			}
		})
	}
}

// Обычный вызов и чтение кэша в разных командах одного хода, в любом порядке
func TestRun_OfflineBesideOnlineCall(t *testing.T) {
	const offline = `{"type":"assistant","timestamp":"2026-10-29T10:01:30Z","message":{"content":[{"type":"tool_use","id":"t9","name":"Bash","input":{"command":"reddy history Оля --since 1d --offline"}}]}}`
	for _, tc := range []struct {
		name  string
		lines []string
		block bool
	}{
		{"только кэш", []string{human, offline}, true},
		{"кэш после обычного", []string{human, history, offline}, false},
		{"обычный после кэша", []string{human, offline, history}, false},
		{"обычный в прошлом ходе", []string{history, human, offline}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runErr(Event{TranscriptPath: writeTranscript(t, tc.lines...), LastMessage: "Ответ Оле ещё не отправлен."})
			if err != nil || got.Block != tc.block {
				t.Fatalf("Run = %+v, %v; block = %v", got, err, tc.block)
			}
			if got.Block && !strings.Contains(got.Reason, "--offline") {
				t.Errorf("подсказка без --offline: %q", got.Reason)
			}
		})
	}
}

func TestRun_MissingTranscript(t *testing.T) {
	got, err := runErr(Event{LastMessage: "Ещё не отправлено: ответ Оле", TranscriptPath: filepath.Join(t.TempDir(), "нет.jsonl")})
	if err != nil {
		t.Fatalf("нет транскрипта — пропуск, не ошибка: %v", err)
	}
	if got.Block || got.Skip != "no transcript" {
		t.Errorf("got %+v, want Skip «no transcript» без остановки", got)
	}
}

// Транскрипт есть, но не читается — ошибка, как раньше
func TestRun_UnreadableTranscript(t *testing.T) {
	_, err := runErr(Event{LastMessage: "Ещё не отправлено: ответ Оле", TranscriptPath: t.TempDir()})
	if !errors.Is(err, tailscan.ErrNotRegular) {
		t.Fatalf("err = %v, ожидалась tailscan.ErrNotRegular для транскрипта-каталога", err)
	}
}

func TestChatOpened_BeyondFirstWindow(t *testing.T) {
	var b strings.Builder
	b.WriteString(human + "\n" + history + "\n")
	filler := `{"type":"assistant","uuid":"f","timestamp":"2026-10-29T10:01:00Z","message":{"content":[{"type":"text","text":"` + strings.Repeat("ж", 1000) + `"}]}}` + "\n"
	for b.Len() < 3*tailscan.Start {
		b.WriteString(filler)
	}
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	checked, err := ChatOpened(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Error("reddy history за первым окном не найден")
	}
}

// runErr — Run с его сбоем вторым значением, как у прежней подписи
func runErr(event Event) (Result, error) {
	r := Run(event)
	return r, r.Failure
}
