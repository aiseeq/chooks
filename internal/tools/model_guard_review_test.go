package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/chooks/internal/core"
)

// TestModelGuardReviewCases — команды ревью правки model-guard-holes (02.12,
// /home/aisee/agent-data/chooks/model-guard-holes/review1.md, review2.md,
// review3.md, review4-run/mine.txt и review5-run/v5*.txt: пробы ревьюеров,
// ложные отказы и расхождения корпуса живых команд). Ожидание каждой — по
// пробе bash 5.3.9 с подставным claude: refuse — claude запускается с
// неодобренной моделью или чужим HOME, allow — с opus и своим HOME или не
// запускается. any — отказ по другой причине (слово из подстановки может
// стать опцией claude — и за обёрткой f; xargs; неизвестная команда перед
// claude; функция из конвейера, которой bash не видит; обёртка со shift
// вокруг одобренного вызова или со словом claude в сообщении, printf --,
// переопределённая или снятая функция, функция, меняющая переменную модели,
// $m во вложенной оболочке, функция внутри here-doc). open — известный
// пропуск вне этой правки (массивы, <(…) файлом скрипта, имя обёртки или
// клиента из $(echo f), base64 или через две переменные, export -f,
// . ./lib.sh, alias, trap, скрипт в файле, `| cat | bash`,
// `bash -c 'bash' <<EOF`, shift при конвейере, IFS перед "$*", "$0" во
// вложенной оболочке, EOF в слове вызова, оболочка за env, nice, stdbuf
// или "$BASH" со склеенным именем клиента). any и open не проверяются
func TestModelGuardReviewCases(t *testing.T) {
	paths, err := filepath.Glob("testdata/model_guard_review*.txt")
	if err != nil || len(paths) == 0 {
		t.Fatalf("нет списков ревью: %v", err)
	}
	tool := modelGuardForTest(t, "opus claude-opus-5-5\n")
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range strings.SplitSeq(string(data), "\n=====\n") {
			head, command, ok := strings.Cut(chunk, "\n")
			if !ok {
				continue
			}
			name, want, _ := strings.Cut(head, " ")
			command = strings.TrimSuffix(command, "\n")
			t.Run(name, func(t *testing.T) {
				result, err := tool.ValidateTool(gitGuardTestContext(t), &core.ToolInput{ToolName: "Bash", Command: command, CWD: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				switch want {
				case "allow", "refuse":
					if result.IsValid != (want == "allow") {
						t.Errorf("%s: allowed=%v, want %s; violations=%v", command, result.IsValid, want, result.Violations)
					}
				case "any", "open":
					t.Logf("%s (%s): allowed=%v", name, want, result.IsValid)
				default:
					t.Fatalf("ожидание %q не из allow, refuse, any, open", want)
				}
			})
		}
	}
}
