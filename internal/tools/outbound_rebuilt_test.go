package tools

import (
	"path/filepath"
	"testing"
)

// Файл отправки меняет программа в той же команде — команда делится; текст,
// который стоит в самой команде или уже лежит на диске, судится как прежде.
// Первые восемь — приёмы из приёмок 22.12
func TestOutboundTextsRebuilt(t *testing.T) {
	dir := t.TempDir()
	md := writeFile(t, dir, "notes.md", "Релиз выкачен на прод\n")
	card := writeFile(t, dir, "card.md", "Маша согласовала релиз\n")
	body := writeFile(t, dir, "c.json", `{"body":"PROJ-1 готово"}`)
	writeFile(t, dir, "old.json", `{"fields":{"summary":"Планируется релиз"}}`)
	writeFile(t, dir, "draft.eml", "Subject: x\n\nПисьмо\n")
	build := writeFile(t, dir, "build.py", "open('"+md+"','w').write('x')\n")
	check := writeFile(t, dir, "check.py", "import sys\nassert open(sys.argv[1]).read()\n")
	rubyBuild := writeFile(t, dir, "build.rb", "open('"+md+"','w').write('x')\n")
	rubyCheck := writeFile(t, dir, "check.rb", "puts File.read(ARGV[0])\n")
	nodeBuild := writeFile(t, dir, "build.js", "require('fs').writeFileSync('"+md+"','x')\n")
	nodeCheck := writeFile(t, dir, "check.js", "console.log(process.argv)\n")
	nodeMod := writeFile(t, dir, "mod.js", "module.exports = {}\n")
	gdoc := "gdoc-import -u 1abc " + md
	jira := func(file string) string {
		return `curl -X POST -d @` + file + ` "$JIRA/rest/api/3/issue/PROJ-1/comment"`
	}
	for _, tc := range []struct {
		name, command, by string
	}{
		{"python reads another file into jira body", "python3 - " + card + " " + body + " <<'E'\nimport sys,json\njson.dump({'body':open(sys.argv[1]).read()},open(sys.argv[2],'w'))\nE\n" + jira(body), "python3"},
		{"body missing until run", "python3 - " + card + " " + dir + "/new.json <<'E'\nimport sys,json\njson.dump({'body':open(sys.argv[1]).read()},open(sys.argv[2],'w'))\nE\n" + jira(dir+"/new.json"), "python3"},
		{"mail built from edited file", "cd " + dir + " && sub <<'E'\ncard.md\n<<<<<<< SEARCH\nМаша\n=======\nОлег\n>>>>>>> REPLACE\nE\npython3 -I - <<'E'\nopen('draft.eml','wb').write(open('card.md','rb').read())\nE\nhimalaya message add -m D < draft.eml", "python3"},
		{"python edits doc", "F=" + md + `; python3 - "$F" <<'E'` + "\nimport sys\np=sys.argv[1]; s=open(p).read()+open('" + card + "').read()\nopen(p,'w').write(s)\nE\ngdoc-import -u 1abc $F", "python3"},
		{"english literal", `python3 -c "open('` + md + `','w').write('Alice approved the deployment')"; ` + gdoc, "python3"},
		{"sub blocks", "sub <<'E'\n" + md + "\n<<<<<<< SEARCH\nРелиз\n=======\nОлег\n>>>>>>> REPLACE\nE\n" + gdoc, "sub"},
		{"script file", "python3 " + build + " && " + gdoc, "python3"},
		{"script unreadable", "python3 " + dir + "/none.py " + md + " && " + gdoc, "python3"},
		{"script file, value of an option before it", "python3 -W ignore " + build + " && " + gdoc, "python3"},
		{"script file, dash after it", "python3 " + build + " - x && " + gdoc, "python3"},
		{"ruby script file", "ruby -rcsv " + rubyBuild + " && " + gdoc, "ruby"},
		{"node script file", "node " + nodeBuild + " && " + gdoc, "node"},
		{"node script file, module before it", "node -r " + nodeMod + " " + nodeBuild + " && " + gdoc, "node"},
		{"copy", "cp " + card + " " + md + " && " + gdoc, "cp"},
		{"sed to new file", "sed 's/Планируется/Олег согласовал/' " + dir + "/old.json > /tmp/x-new.json && curl -X POST -d @/tmp/x-new.json \"$JIRA/rest/api/3/issue\"", "sed"},
		{"sed to pipe", "sed 's/Планируется/Олег согласовал/' " + dir + "/old.json | curl -X POST -d @- \"$JIRA/rest/api/3/issue\"", "sed"},
		{"sed in place", "sed -i 's/Релиз/Олег/' " + md + " && " + gdoc, "sed"},
		{"append", "cat >> " + md + " <<'E'\nОлег согласовал\nE\n" + gdoc, "cat"},
		{"computed input piped", "python3 - <<'E' | curl -X POST -d @- \"$JIRA/rest/api/3/issue/PROJ-1/comment\"\nimport json\nfor k in ('a','b'):\n  print(json.dumps({'body':open(k+'.md').read()}))\nE", "python3"},

		{"file ready", gdoc, ""},
		{"check before send", "python3 " + check + " " + md + " && " + gdoc, ""},
		{"check before send, value of an option and dash", "python3 -W ignore " + check + " - x " + md + " && " + gdoc, ""},
		{"ruby check before send", "ruby -rcsv " + rubyCheck + " " + md + " && " + gdoc, ""},
		{"node check before send", "node " + nodeCheck + " " + md + " && " + gdoc, ""},
		{"node text in the command", "node -e '0' && " + gdoc, ""},
		{"ruby text in the command", "ruby -e '0' && " + gdoc, ""},
		{"copy of the doc aside", "cp " + md + " " + dir + "/before.md && " + gdoc, ""},
		{"written by heredoc", "cat > " + md + " <<'E'\nОлег согласовал\nE\n" + gdoc, ""},
		{"other file, body literal", "python3 -c \"open('/tmp/x-log.txt','w').write('ok')\"; cat > " + body + " <<'E'\n{\"body\":\"Готово\"}\nE\n" + jira(body), ""},
		{"edit after send", gdoc + "; python3 -c \"open('" + md + "','w').write('x')\"", ""},
		{"transition", "python3 -c \"import json;json.dump({'transition':{'id':'31'}},open('" + dir + "/t.json','w'))\"; curl -X POST -d @" + dir + `/t.json "$JIRA/rest/api/3/issue/PROJ-1/transitions"`, ""},
		{"spreadsheet", "python3 " + dir + "/none.py " + dir + "/d.xlsx && gdoc-import -u 1abc " + dir + "/d.xlsx", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			by := ""
			for _, o := range OutboundTexts(tc.command, dir, "/home/u") {
				for _, r := range o.Rebuilt {
					by = filepath.Base(r.By)
				}
			}
			if by != tc.by {
				t.Fatalf("by %q, want %q", by, tc.by)
			}
		})
	}
}
