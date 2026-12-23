package notifier

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// Announce запускает свой бинарь (WatchCommand): под go test это бинарь
// тестов, и без отказа копия исполнила бы все тесты и запустила следующую
func TestMain(m *testing.M) {
	for _, arg := range os.Args[1:] {
		if !strings.HasPrefix(arg, "-test.") {
			fmt.Fprintf(os.Stderr, "notifier test binary refuses positional argument %q\n", arg)
			os.Exit(2)
		}
	}
	os.Exit(m.Run())
}
