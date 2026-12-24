package tools

import "testing"

// Команды сняты с живой работы: их отклоняли зря. Рядом с каждой группой —
// соседи, которые обязаны отклоняться
func TestKillGuardLiveCommands(t *testing.T) {
	const unparsed = `cd /tmp/frag; for f ".skills-SKILL.md/99-1.md"; do cat -n "$f"; done; `
	for _, tc := range []struct {
		name            string
		allowed, denied []string
	}{
		{"own child", []string{
			`mkdir -p pp && (./pp/sleeper 5 & sleep 0.3; cat /proc/$!/comm; pgrep -x sleeper; kill $!)`,
			`W=/tmp/check; until [ -f $W/names.log ]; do read -t 1 < /dev/zero || true; done 2>/dev/null & P=$!; wfor line 'JOB_END' $W/copies.log --timeout 170s; echo wfor=$?; kill $P 2>/dev/null; tail -1 $W/copies.log`,
			`bash -c '( trap "echo got; exit 5" INT; sleep 2 ) & p=$!; sleep 0.3; kill -INT $p; wait $p; echo rc=$?'`,
		}, []string{
			`sleep 5 & P=$PPID; kill $P`,
			`sleep 5 & P=$!; read P < pid; kill $P`,
			`sleep 5 & P=$!; P=$(pgrep -f server); kill $P`,
			`sleep 5 & P=$!; kill -TERM -- -$P`,
			`ssh pc 'sleep 5 & p=$!; kill $p'`,
		}},
		{"literal pid", []string{
			`date '+%T %Z'; for p in 1438178 2650812; do c=$(tr '\0' ' ' < /proc/$p/cmdline 2>/dev/null); case "$c" in "graft go-single -- -race"*) echo "TERM $p"; kill -TERM $p;; *) echo "$p не тот: ${c:0:80}";; esac; done; sleep 20`,
			`P=1438178; if [ "$(readlink /proc/$P/fd/1)" = "$S/front2.log" ]; then kill -INT "$P" && echo "cancel sent to own queued run"; fi`,
		}, []string{
			`for p in 1438178 2100; do kill -TERM $p; done`,
			`for p in 1438178 1; do kill -TERM $p; done`,
			`P=3000; kill $P`,
			`P="9 -1"; kill $P`,
			`for p in $(pgrep -f server) 1438178; do kill $p; done`,
			`ssh pc 'for p in 2355564 2392835; do kill -TERM $p; done'`,
		}},
		{"known pattern", []string{
			`S=/tmp/scratchpad; W=/tmp/w; pkill -f "^python3 -I $S/mutate.py"; tail -4 $S/mut1.txt | cut -c1-300`,
			"S=/tmp/scratchpad\nls $S/mut.log 2>&1 | head; pkill -TERM -f \"^timeout 58m bash $S/stage2.sh\"; sleep 1",
		}, []string{
			`S=claude; pkill -f "$S"`,
			`S=/tmp/x; ls /tmp/x/run.sh; pkill -f "$S/run.sh"`,
			`pkill -f "$S/run.sh"`,
			`[ -d /tmp/x ] && S=/tmp/x; pkill -f "$S/run.sh"`,
			`S=/tmp/x; ssh pc "pkill -f $S/run.sh"`,
		}},
		{"known script", []string{
			`A=/tmp/acc/two; kill 1080914; timeout 585 bash -c "until [ \$(cat $A/base.txt 2>/dev/null | wc -l) -ge 250 ]; do sleep 3; done"; wc -l $A/*.txt; date`,
			`S=$(mktemp -d); timeout 420 bash -c "while kill -0 635822 2>/dev/null && ! grep -qE 'ГРУППА 5|ПРОВАЛ' $S/deploy.log; do sleep 4; done"`,
		}, []string{
			`kill 1080914; graft exec --heavy -- sh -c "$(cat /tmp/full.sh)"`,
			`S=/tmp/x; bash -c "until grep -q ok $S/log; do kill 2100; done"`,
			`S=/tmp/x; bash -c "until grep -q ok $S/log; do kill $X; done"`,
			`S='x; kill 1'; bash -c "grep -q $S"`,
			`S=/tmp/x; ssh pc "bash -c \"until grep -q ok $S/log; do kill \$p; done\""`,
		}},
		{"unparsed without kill", []string{
			unparsed + `cat skills-list`,
		}, []string{
			unparsed + `kill 2100`,
			unparsed + `systemctl --user kill-x`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, command := range tc.allowed {
				if r := validateKill(t, command); !r.IsValid {
					t.Errorf("отклонена зря: %s\n%v", command, r.Suggestions)
				}
			}
			for _, command := range tc.denied {
				if validateKill(t, command).IsValid {
					t.Errorf("обязана отклоняться: %s", command)
				}
			}
		})
	}
}

func TestModelGuardLiveCommands(t *testing.T) {
	tool := modelGuardForTest(t, "opus claude-opus-9-1\nterra gpt-9.1-terra\nluna gpt-9-luna\n")
	runClientOptionCases(t, tool, []clientOptionCase{
		{"sessions in loop", `timeout 30m bash -c 'until cl --cl-ls --under /tmp/work 2>/dev/null | grep -q "^build-master"; do sleep 30; done; echo BACK'; echo "exit $?"`, true, ""},
		{"sessions after source", `source /tmp/work/.env.site; cl --cl-ls --under /tmp/work 2>&1 | cut -c1-160 | head -12`, true, ""},
		{"help after variable command", `G="git --git-dir=$HOME/x.git --work-tree=$HOME"; cd ~ && $G ls-files | head -3; cl -h 2>&1 | grep -iE 'restart' | head -6`, true, ""},
		{"version after variable command", `CH="$HOME/clickhouse client --port 19000"; $CH -q "SELECT 1"; claude --version 2>&1 | head -1`, true, ""},
		{"path in unparsed command", `for t in a b; do . <(grep -E '^(REPO|COMMIT)=' $t/meta.env); done; for f "x"; do ls ~/.local/share/claude/versions; done`, true, ""},
		{"models in loop", `O=/tmp/run; for m in luna terra; do worker run --brief $O/brief-$m.md --class ревью --model $m --no-edit --write $O --task bench-$m 2>&1 | tail -3; done`, true, ""},

		{"launch after variable command", `CH="$HOME/clickhouse client"; $CH -q "SELECT 1"; claude -p --model opus hi`, false, "после неизвестной команды"},
		{"launch after source", `source /tmp/work/.env.site; claude -p --model opus hi`, false, "source или eval"},
		{"launch in unparsed command", `for f "x"; do /usr/bin/claude -p hi; done`, false, "не разобрана"},
		{"launch by version path in unparsed command", `for f "x"; do ~/.local/share/claude/versions/2.1.332 -p hi; done`, false, "не разобрана"},
		{"version inside ssh", `timeout 20 ssh pc 'claude --version; ls -la ~/.claude 2>/dev/null | head -20'`, false, "изменяемого определения"},
		{"foreign model in loop", `for m in luna sonnet; do worker run --bench --model $m; done`, false, `"sonnet" не одобрена`},
		{"computed model in loop", `for m in luna $(cat models); do worker run --bench --model $m; done`, false, "модель задана переменной"},
	})
}
