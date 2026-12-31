package claimcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/chooks/internal/questioncheck"
)

// outboundJudge отвечает по тексту действия во входе и запоминает вход
type outboundJudge struct {
	body  string
	calls int
	reply func(answer string) string
}

func (j *outboundJudge) Model() string { return "stub" }
func (j *outboundJudge) Ask(_ context.Context, _ string, body string) (string, questioncheck.Usage, error) {
	j.body = body
	j.calls++
	var in struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		return "", questioncheck.Usage{}, fmt.Errorf("judge input: %w", err)
	}
	return j.reply(in.Answer), questioncheck.Usage{}, nil
}

// outboundTranscript — ход: проверка тикета без вопроса Олегу и вызов
// записи комментария id out1
func outboundTranscript(t *testing.T, command string) string {
	return fixture(t,
		ev("user", "2026-01-01T00:00:00Z", "отпиши в SHOP-111, что дальше"),
		ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "Bash", "input": map[string]any{"command": "curl -s $J/rest/api/3/issue/SHOP-111"}}}),
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": `{"key":"SHOP-111","fields":{"status":{"name":"In Progress"}}}`}}}},
		map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "origin": map[string]any{"kind": "task-notification"}, "message": map[string]any{"content": "<task-notification><result>Олегу 16.12 пришли две премии</result></task-notification>"}},
		ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "tool_use", "id": "out1", "name": "Bash", "input": map[string]any{"command": command}}}),
	)
}

// Положительный контроль приёмки: «ждёт ответа Олега» без ссылки на
// вопрос — отказ; тот же текст со ссылкой на сообщение с вопросом — пропуск.
// Судья подменён: проверяется, что хук отдаёт ему текст действия и канал и
// по его ответу отказывает или пропускает
func TestOutboundDeniesUnsourcedClaim(t *testing.T) {
	judge := &outboundJudge{reply: func(answer string) string {
		if strings.Contains(answer, "https://") {
			return `{"final":"SHOP-111 ждёт ответа Олега","sourced":false,"marked":true,"evidence":"ссылка в тексте"}`
		}
		return `{"final":"SHOP-111 ждёт ответа Олега","sourced":false,"marked":false,"evidence":"переписка с Олегом"}`
	}}
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	bare := "SHOP-111 ждёт ответа Олега"
	path := outboundTranscript(t, "curl -X POST $J/rest/api/3/issue/SHOP-111/comment -d @/tmp/c.json")
	got := h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: bare})
	if !got.Block || got.Result != OutcomeDeny || !strings.Contains(got.Reason, "«SHOP-111 ждёт ответа Олега»") || !strings.Contains(got.Reason, "jira") {
		t.Fatalf("bare: %+v", got)
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(judge.body), &in); err != nil {
		t.Fatal(err)
	}
	if in["event"] != EventOutbound || in["answer"] != bare || in["channel"] != "jira" || in["turnTools"] == nil {
		t.Fatalf("judge input: %s", judge.body)
	}
	if !strings.Contains(judge.body, "rest/api/3/issue/SHOP-111") {
		t.Fatalf("judge does not see the turn's calls: %s", judge.body)
	}
	// Итог суб-агента этого хода судья видит: агент на него опирается
	if n := strings.Count(judge.body, "пришли две премии"); n != 1 {
		t.Fatalf("subagent report is in the input %d times: %s", n, judge.body)
	}
	linked := bare + " (вопрос: https://chat.example/m/1)"
	got = h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: linked})
	if got.Block || got.Result != OutcomePass {
		t.Fatalf("linked: %+v", got)
	}
	// Тот же текст после отказа проходит без судьи, как у письма
	calls := judge.calls
	got = h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: bare})
	if got.Block || got.Result != OutcomeRetrySame || judge.calls != calls {
		t.Fatalf("retry same: %+v, calls %d→%d", got, calls, judge.calls)
	}
}

// Ответ судьи без утверждения или с подтверждённым — пропуск
func TestOutboundReason(t *testing.T) {
	yes, no := true, false
	final, empty, ev := "сделано", "", "git log"
	for _, tc := range []struct {
		name string
		e    Entry
		deny bool
	}{
		{"nothing", Entry{Final: &empty, Sourced: &yes, Marked: &no, Evidence: &ev}, false},
		{"sourced", Entry{Final: &final, Sourced: &yes, Marked: &no, Evidence: &ev}, false},
		{"marked", Entry{Final: &final, Sourced: &no, Marked: &yes, Evidence: &ev}, false},
		{"bare", Entry{Final: &final, Sourced: &no, Marked: &no, Evidence: &ev}, true},
	} {
		if got := OutboundReason(tc.e, "jira", "сделано"); (got != "") != tc.deny {
			t.Fatalf("%s: %q", tc.name, got)
		}
	}
}

// Отказы соседним текстам хода не снимают проверку со следующего
func TestOutboundEachTextJudged(t *testing.T) {
	judge := &outboundJudge{reply: func(answer string) string {
		return fmt.Sprintf(`{"final":%q,"sourced":false,"marked":false,"evidence":"вывод команды"}`, answer)
	}}
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	path := outboundTranscript(t, "curl -X POST $J/rest/api/3/issue/PROJ-1/comment -d @/tmp/c.json")
	for i, text := range []string{"выкачено", "проверено", "согласовано", "оплачено"} {
		got := h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: text})
		if !got.Block || got.Result != OutcomeDeny || judge.calls != i+1 {
			t.Fatalf("text %d: %+v, judge calls %d", i+1, got, judge.calls)
		}
	}
}

// Метка «на ЧЧ:ММ» позже отправки — отказ без судьи, как у письма; повтор
// снимает только его, утверждения текста судятся
func TestOutboundLateMark(t *testing.T) {
	judge := &outboundJudge{reply: func(string) string {
		return `{"final":"выкачено на 23:59","sourced":false,"marked":false,"evidence":"вывод выкатки"}`
	}}
	h := testHook(t, judge)
	h.Prompt = PromptOutbound
	h.LateMarks = func(string, time.Time) ([]TimeMark, error) { return []TimeMark{{Text: "на 23:59", AheadS: 600}}, nil }
	path := outboundTranscript(t, "curl -X POST $J/rest/api/3/issue/PROJ-1/comment -d @/tmp/c.json")
	got := h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: "выкачено на 23:59"})
	if !got.Block || judge.calls != 0 {
		t.Fatalf("%+v, calls %d", got, judge.calls)
	}
	got = h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: "выкачено на 23:59"})
	if !got.Block || got.Result != OutcomeDeny || !strings.Contains(got.Reason, "вывод выкатки") || judge.calls != 1 {
		t.Fatalf("retry after the time denial: %+v, calls %d", got, judge.calls)
	}
	got = h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "out1", Channel: "jira", Text: "выкачено на 23:59"})
	if got.Block || got.Result != OutcomeRetrySame || judge.calls != 1 {
		t.Fatalf("retry after the judge: %+v, calls %d", got, judge.calls)
	}
}

// Источник в предложении с утверждением снимает отказ; ссылка на саму
// задачу и источник соседнего предложения — нет
func TestSourceBeside(t *testing.T) {
	const claim = "SHOP-111 ждёт ответа Олега"
	for _, tc := range []struct {
		text string
		want bool
	}{
		{claim, false},
		{claim + ", вопрос задан здесь: https://chat.example/chat/17/4411", true},
		{claim + " (https://j.example/browse/SHOP-111?focusedCommentId=51234).", true},
		{claim + " (https://j.example/browse/SHOP-111).", false},
		{claim + ", Telegram, чат с Олегом, #4411", true},
		{"По словам Маши, " + claim + ".", true},
		{claim + ", не проверено", true},
		{claim + "\nhttps://chat.example/m/1", true},
		{claim + ". Проверено на https://test.example/reports/1", false},
		{"Отчёт: https://test.example/reports/1\n" + claim, false},
		{"другой текст", false},
		{"Сборка https://ci.example/1 готова. " + claim, false},
		{"Влито в PR #123, " + claim, false},
		{claim + ". https://ci.example/t показывает сборку.", false},
		{"См. https://ci.example/45. «" + claim + "».", false},
		{claim + ".\nhttps://chat.example/m/1\nДальше по плану", true},
		{claim + " (см. https://chat.example/m/1).", true},
		{claim + ". Дальше по https://test.example/2 всё готово", false},
		{claim + ". [Отчёт о сборке](https://chat.example/123).", false},
		{"[Сборка](https://chat.example/123). **" + claim + "**.", false},
		{"**Сборка** https://chat.example/123. _" + claim + "_", false},
		{"**" + claim + "** ([вопрос](https://chat.example/123)).", true},
		{"[" + claim + "](https://chat.example/123)", true},
	} {
		if got := sourceBeside(tc.text, claim); got != tc.want {
			t.Errorf("%q: %v", tc.text, got)
		}
	}
}

// Claude Code пишет запись вызова в транскрипт то до хука, то только после
// него. Записи нет — судья всё равно получает текст и ход до конца файла
func TestOutboundJudgesCallMissingFromTranscript(t *testing.T) {
	// Ожидание записи идёт на часах synctest, счёт - на настоящих: предел 3 с
	// ловит лишнюю работу, которой виртуальные часы не видят
	realStart := time.Now()
	synctest.Test(t, func(t *testing.T) {
		judge := &outboundJudge{reply: func(string) string {
			return `{"final":"SHOP-111 ждёт ответа Олега","sourced":false,"marked":false,"evidence":"переписка с Олегом"}`
		}}
		h := testHook(t, judge)
		h.Prompt = PromptOutbound
		h.Budget = time.Minute // ожидание урезается до трети бюджета
		path := outboundTranscript(t, "curl -X POST $J/rest/api/3/issue/SHOP-111/comment -d @/tmp/c.json")
		started := time.Now()
		got := h.Outbound(context.Background(), OutboundEvent{SessionID: "s1", TranscriptPath: path, ToolUseID: "not-written-yet", ToolName: "Bash",
			ToolInput: json.RawMessage(`{"command":"curl -X POST $J/rest/api/3/issue/SHOP-111/transitions -d @/tmp/t.json"}`), Channel: "jira", Text: "SHOP-111 ждёт ответа Олега"})
		if !got.Block || got.Result != OutcomeDeny {
			t.Fatalf("got %+v", got)
		}
		if spent := time.Since(started); spent > outboundWait+3*time.Second {
			t.Errorf("hook waited %s", spent)
		}
		for _, want := range []string{"отпиши в SHOP-111", "rest/api/3/issue/SHOP-111", "In Progress", "пришли две премии", "SHOP-111/transitions"} {
			if !strings.Contains(judge.body, want) {
				t.Errorf("judge does not see %q: %s", want, judge.body)
			}
		}
	})
	if spent := time.Since(realStart); spent > 3*time.Second {
		t.Errorf("hook worked %s besides waiting", spent)
	}
}

// Окно хвоста длинной беседы ищет вызовы по словам текста отправки, а не
// ответа хода: ход, где агент ничего не написал, судится как любой другой
func TestOutboundLongTranscriptWithoutAgentText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		use := func(id, command string) map[string]any {
			return ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": command}}})
		}
		result := func(id, content string) map[string]any {
			return map[string]any{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}}}}
		}
		events := []any{ev("user", "2026-01-01T00:00:00Z", "первый вопрос")}
		// окно контекста — 2000 строк: беседа длиннее него и больше первого окна чтения
		for i := range 1600 {
			id := fmt.Sprintf("old%d", i)
			events = append(events, ev("user", "2026-01-01T00:00:00Z", "ещё вопрос"), use(id, "ls"), result(id, strings.Repeat("вывод ", 80)),
				ev("assistant", "2026-01-01T00:00:02Z", []any{map[string]any{"type": "text", "text": "готово"}}),
				map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": "2026-01-01T00:00:02Z"})
		}
		events = append(events, ev("user", "2026-01-01T00:00:03Z", "отпиши в SHOP-111"), use("out1", "curl -X POST"))
		path := fixture(t, events...)
		for _, id := range []string{"out1", "not-written-yet"} {
			judge := &outboundJudge{reply: func(string) string { return `{"final":"","sourced":false,"marked":false,"evidence":""}` }}
			h := testHook(t, judge)
			h.Prompt = PromptOutbound
			got := h.Outbound(context.Background(), OutboundEvent{SessionID: "s-" + id, TranscriptPath: path, ToolUseID: id, Channel: "jira", Text: "Подпись поля изменена"})
			if got.Result != OutcomePass || judge.calls != 1 {
				t.Errorf("%s: %+v, judge calls %d", id, got, judge.calls)
			}
		}
	})
}

// Ответ пользователя из прошлого хода виден судье текста людям, и перед
// отправкой, и в ответе (Stop с черновиком): без него «пользователь согласовал»
// получало отказ при живом ответе в этой же сессии. Служебная запись с теми же
// словами — не его слова
func TestOutboundInputShowsEarlierUserReply(t *testing.T) {
	const reply = "«Опубликовать ответ Олегу в SHOP-111?» — а"
	names := func(t *testing.T, record, answer string) string {
		path := fixture(t,
			ev("user", "2026-01-01T00:00:00Z", record),
			ev("assistant", "2026-01-01T00:00:01Z", []any{map[string]any{"type": "text", "text": "Принял."}}),
			ev("user", "2026-01-01T00:00:02Z", "теперь обнови документ"),
			ev("assistant", "2026-01-01T00:00:03Z", []any{map[string]any{"type": "tool_use", "id": "out1", "name": "Bash", "input": map[string]any{"command": "gdoc-import -u doc.md"}}}),
		)
		in, err := BuildInput(context.Background(), path, 4, Options{Answer: answer})
		if err != nil {
			t.Fatal(err)
		}
		var shown []string
		for _, tool := range in.Context.MatchingTools {
			shown = append(shown, tool.Name+": "+tool.Output)
		}
		return strings.Join(shown, "\n")
	}
	const text = "Ответ Олегу в SHOP-111: «а»"
	for _, c := range []struct{ name, record, answer, want string }{
		{"reply", reply, text, "human: " + reply},
		// точка в конце предложения - не часть слова
		{"word before a full stop", "Публикуем SHOP-111? — да", "Согласовано в SHOP-111.", "human: Публикуем SHOP-111? — да"},
		{"reply with a reminder", "<system-reminder>SHOP-111 закрыт</system-reminder>\n" + reply, text, "human: " + reply},
		{"answer of the turn, not a text for people", reply, "", ""},
		{"shell command", "<bash-input>echo '" + reply + "'</bash-input>", text, ""},
		{"shell output", "<bash-stdout>" + reply + "</bash-stdout><bash-stderr></bash-stderr>", text, ""},
		{"slash command", "<command-message>go</command-message>\n<command-name>/go</command-name>\n" + reply, text, ""},
		{"slash command output", "<local-command-stdout>" + reply + "</local-command-stdout>", text, ""},
		{"only a reminder", "<system-reminder>" + reply + "</system-reminder>", text, ""},
		{"interrupted", "[Request interrupted by user] " + reply, text, ""},
		{"notification", "<task-notification><result>" + reply + "</result></task-notification>", text, "task-notification: <task-notification><result>" + reply + "</result></task-notification>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := names(t, c.record, c.answer); got != c.want {
				t.Fatalf("matchingTools:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}
