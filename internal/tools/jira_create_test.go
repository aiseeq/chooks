package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

const jiraWrapper = `J(){ curl -s -K <(printf 'user = "%s:%s"\n' "$JIRA_EMAIL" "$JIRA_API_TOKEN") -H 'Content-Type: application/json' "$@"; }; `

func jiraCreateForTest(t *testing.T) *JiraCreateTool {
	t.Helper()
	tool, err := NewJiraCreateTool(core.ToolConfig{Enabled: true}, modelGuardForTest(t, "").Logger())
	if err != nil {
		t.Fatal(err)
	}
	return tool
}

// Прямое создание задачи Jira — отказ с командой jira-new; всё прочее с Jira
// и упоминания адреса в тексте проходят (jira-create-through-check-1222)
func TestJiraCreate(t *testing.T) {
	dir := t.TempDir()
	onDisk := filepath.Join(dir, "sub.sh")
	if err := os.WriteFile(onDisk, []byte(jiraWrapper+`J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d "$B"`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		".lib":      jiraWrapper + `create(){ J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d @"$1"; }; comment(){ J -X POST "$JIRA_BASE_URL/rest/api/3/issue/$1/comment" -d "$2"; }`,
		".modes.sh": jiraWrapper + `case $1 in create) J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d @"$2";; comment) J -X POST "$JIRA_BASE_URL/rest/api/3/issue/$2/comment" -d @b.json;; esac`,
	} {
		if err := os.WriteFile(onDisk+name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, command string
		denied        bool
	}{
		{"file body", `curl -s -X POST -d @/tmp/b.json "$JIRA_BASE_URL/rest/api/3/issue"`, true},
		{"stdin body", `jq -n '{}' | curl -s --data-binary @- "$JIRA_BASE_URL/rest/api/2/issue"`, true},
		{"address before the body", `curl "$JIRA_BASE_URL/rest/api/3/issue" --json '{"fields":{}}'`, true},
		{"trailing slash and query", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/?updateHistory=true"`, true},
		{"bulk", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/bulk"`, true},
		{"wrapper", jiraWrapper + `J -X POST "$JIRA_BASE_URL/rest/api/3/issue" --data @b.json`, true},
		{"address in a variable", jiraWrapper + `A="$JIRA_BASE_URL/rest/api/3"; J -X POST "$A/issue" -d @b.json`, true},
		{"whole address in a variable", jiraWrapper + `B="$JIRA_BASE_URL/rest/api/3/issue"; J -X POST -d @b.json "$B"`, true},
		{"path glued with all words", `j(){ curl -s "$JIRA_BASE_URL/rest/api/3/$@"; }; j issue -X POST -d @b.json`, true},
		{"path glued with the first word", `j(){ curl -s "$JIRA_BASE_URL/rest/api/3/$1" "${@:2}"; }; j issue -X POST -d @b.json`, true},
		{"in a loop with the answer captured", jiraWrapper + `for f in a b; do R=$(J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d @$f.json); echo "$R"; done`, true},
		{"script from a heredoc", "cat > /tmp/post.sh <<'EOF'\n" + jiraWrapper + "J -X POST \"$JIRA_BASE_URL/rest/api/3/issue\" -d @b.json\nEOF\nbash /tmp/post.sh", true},
		{"script on disk", "bash " + onDisk + ` 1h "Заголовок"`, true},

		{"function called by a function", jiraWrapper + `mk(){ J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d @"$1"; }; all(){ mk a.json; }; all`, true},
		{"sourced function called", "source " + onDisk + `.lib; create b.json`, true},
		{"edited by another command before", "sed -i s/a/b/ other.txt && bash " + onDisk, true},

		{"script with shell options", "bash -euo pipefail " + onDisk + " b.json", true},
		{"body built by a program first", "python3 - <<'E'\nimport json\njson.dump({'fields': {'summary': 'x'}}, open('b.json', 'w'))\nE\nbash " + onDisk + " b.json", true},
		{"syntax check with a trace", "bash -nx " + onDisk, false},
		{"wrapped function not called", jiraWrapper + `mk(){ J -X POST "$JIRA_BASE_URL/rest/api/3/issue" -d @b.json; }; J -X POST "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment" -d @b.json`, false},
		{"address changed to a comment", `U="$JIRA_BASE_URL/rest/api/3/issue" && U="$U/PROJ-1/comment" && curl -d @b.json "$U"`, false},
		{"key empty at first", `K=""; [ -f key ] && K=$(cat key); curl -X PUT -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/$K"`, false},
		{"another function of the library", "source " + onDisk + `.lib; comment PROJ-1 "text"`, false},
		{"function not called", `mk(){ curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue"; }; cm(){ curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/$1/comment"; }; cm PROJ-1`, false},
		{"mode of a script", "bash " + onDisk + `.modes.sh comment PROJ-1`, false},
		{"script fixed by sed", `sed -i 's#^J -X POST.*#jira-new "$1"#' ` + onDisk + " && bash " + onDisk + " b.json", false},
		{"script fixed by sub", `sub 'J -X POST' 'jira-new b.json #' ` + onDisk + " && bash " + onDisk, false},
		{"script replaced", "cp /tmp/good.sh " + onDisk + " && bash " + onDisk, false},
		{"syntax check", "bash -n " + onDisk, false},
		{"edit", jiraWrapper + `J -X PUT -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1"`, false},
		{"edit by a variable", jiraWrapper + `B="$JIRA_BASE_URL/rest/api/3/issue"; J -X PUT -d @b.json "$B/PROJ-1"`, false},
		{"edit glued", `j(){ curl -s "$JIRA_BASE_URL/rest/api/3/$1" "${@:2}"; }; j issue/PROJ-1 -X PUT -d @b.json`, false},
		{"comment", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/comment"`, false},
		{"transition", `curl -d '{"transition":{"id":"2"}}' "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/transitions"`, false},
		{"worklog", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/PROJ-1/worklog"`, false},
		{"link", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issueLink"`, false},
		{"bulk read", `curl -d @b.json "$JIRA_BASE_URL/rest/api/3/issue/bulkfetch"`, false},
		{"create metadata", `curl "$JIRA_BASE_URL/rest/api/3/issue/createmeta?projectKeys=PROJ"`, false},
		{"backlog", `curl -X POST --data '{"issues":["PROJ-1"]}' "$JIRA_BASE_URL/rest/agile/1.0/backlog/issue"`, false},
		{"search", `curl -G "$JIRA_BASE_URL/rest/api/3/search/jql" --data-urlencode 'jql=issue in (PROJ-1)'`, false},
		{"plain read", `curl -s "$JIRA_BASE_URL/rest/api/3/issue"`, false},
		{"transfer", `tk transfer pay-limit --estimate 1h`, false},
		{"checked command", `jira-new /tmp/b.json`, false},
		{"text of a ticket", "tk new x --text - <<'EOF'\ncurl -X POST -d @b.json \"$JIRA_BASE_URL/rest/api/3/issue\"\nEOF", false},
		{"document", "cat > /tmp/brief.md <<'EOF'\ncurl -X POST -d @b.json \"$JIRA_BASE_URL/rest/api/3/issue\"\nEOF", false},
		{"grep", `grep -rn 'curl -X POST .*rest/api/3/issue"' docs`, false},
		{"printed", `echo 'curl -X POST -d @b.json https://x/rest/api/3/issue'`, false},
	}
	tool := jiraCreateForTest(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: tc.command, CWD: dir})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsValid == tc.denied {
				t.Fatalf("denied = %v, want %v", !result.IsValid, tc.denied)
			}
			if tc.denied && !strings.Contains(strings.Join(result.Suggestions, "\n"), "jira-new ТЕЛО.json") {
				t.Errorf("no command in the refusal: %+v", result)
			}
		})
	}
}

// jira-new отправляет то же тело, что curl на /issue: судье идёт его текст
func TestOutboundJiraNew(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"fields":{"summary":"Олег согласовал лимит"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string]string{
		"file":          `jira-new b.json`,
		"home":          `jira-new ~/b.json`,
		"variable":      `D=$HOME; jira-new "$D/b.json"`,
		"path":          `/opt/tools/jira-new b.json --despite "Мастер: замечание неверно"`,
		"despite first": `jira-new --despite "Мастер: замечание неверно" b.json`,
		"stdin":         "jira-new - <<'E'\n{\"fields\":{\"summary\":\"Олег согласовал лимит\"}}\nE",
	} {
		got := OutboundTexts(command, dir, dir)
		if len(got) != 1 || got[0].Channel != outboundIssue || !strings.Contains(got[0].Text, "Олег согласовал лимит") || len(got[0].Unreadable) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := OutboundTexts(`jira-new -h`, dir, "/home/u"); len(got) != 0 {
		t.Errorf("help: %+v", got)
	}
}
