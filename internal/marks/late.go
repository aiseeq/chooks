package marks

import (
	"strings"
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// lateSlack — на сколько метка может обогнать отправку: до 30 с вперёд —
// округление до ближайшей минуты, разметчики расходились на 25 с
// (fed786ea:989), тикет marks-rule-holdout
const lateSlack = 30 * time.Second

// late — метка проверки позже отправки сообщения
func (m Mark) late(sent time.Time) bool {
	return m.Checked() && m.Time.Sub(sent) > lateSlack
}

// Late — метки проверки сообщения, которые позже его отправки в sent; пояс
// меток без пояса — пояс sent. Ошибка — как у Marks: метки до неё отданы
func Late(text string, sent time.Time) ([]claimcheck.TimeMark, error) {
	found, err := Marks(text, sent, sent.Location())
	lines := strings.Split(text, "\n")
	var out []claimcheck.TimeMark
	for _, m := range found {
		if m.late(sent) {
			out = append(out, claimcheck.TimeMark{Text: m.Text, Line: strings.TrimSpace(lines[m.Line]),
				AheadS: int(m.Time.Sub(sent) / time.Second)})
		}
	}
	return out, err
}
