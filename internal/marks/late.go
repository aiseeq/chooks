package marks

import (
	"time"

	"github.com/aiseeq/chooks/internal/claimcheck"
)

// late — метка на ahead позже отправки сообщения. До 30 с вперёд —
// округление до ближайшей минуты: разметчики расходились на 25 с
// (fed786ea:989), тикет marks-rule-holdout
func late(ahead time.Duration) bool { return ahead > 30*time.Second }

// Late — метки проверки сообщения, которые позже его отправки в sent; пояс
// меток без пояса — пояс sent. Ошибка — как у Marks: метки до неё отданы
func Late(text string, sent time.Time) ([]claimcheck.TimeMark, error) {
	found, err := Marks(text, sent, sent.Location())
	var out []claimcheck.TimeMark
	for _, m := range found {
		if ahead := m.Time.Sub(sent); m.Checked() && late(ahead) {
			out = append(out, claimcheck.TimeMark{Text: m.Text, AheadS: int(ahead / time.Second)})
		}
	}
	return out, err
}
