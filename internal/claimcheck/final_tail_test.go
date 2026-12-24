package claimcheck

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Возврат итога велит не пересказывать подтверждённое и начинать исправленный
// ответ с верного факта; помеченный итог не возвращается. Источник соседней
// фразы и слово «похоже» — не пометка: такой итог возвращается
func TestStopFinalReturnText(t *testing.T) {
	for _, tc := range []struct {
		name, final string
		marked      bool
		block       bool
	}{
		{"источник у соседней фразы", "Похоже, платёж пойдёт из резерва.", false, true},
		{"тот же вывод с пометкой", "По словам projectA, платёж пойдёт из резерва, не проверено.", true, false},
		{"состояние работы по памяти", "Отчёт за квартал уже собирается.", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := testHook(t, &stubJudge{answer: func(string) (string, error) {
				return fmt.Sprintf(`{"final":%q,"sourced":false,"marked":%t,"evidence":"журнал платежей."}`, tc.final, tc.marked), nil
			}})
			h.Prompt = "v9"
			got := h.Stop(context.Background(), stopEvent(t))
			if got.Block != tc.block {
				t.Fatalf("outcome %+v", got)
			}
			if !tc.block {
				return
			}
			for _, want := range []string{tc.final, "Чем проверить: журнал платежей. Прошлый ответ", "Проверь утверждение и ответь по итогу проверки сразу, до другой работы", "Подтвердилось — одна короткая строка: чем и когда проверено", "прошлый ответ не пересказывай", "Проверить нечем или проверка ещё идёт — одна короткая строка: что именно не проверено", "исправленный ответ целиком", "начни с верного факта", "что в прошлом ответе было неверно", "«поправлю себя» и «уточню» не пиши"} {
				if !strings.Contains(got.Reason, want) {
					t.Errorf("reason %q lacks %q", got.Reason, want)
				}
			}
		})
	}
}
