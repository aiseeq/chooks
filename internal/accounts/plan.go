package accounts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/akit/v2/rates"
)

// UnitPlanUSD — цена подписки, в % недели которой показывается расход
// учётки (пользователь 12.11: «пока что показывается в % от $200, а надо от
// $100»; так же считает страница Сна)
const UnitPlanUSD = 100

// ratesProvider — поставщик учёток Claude в файле курсов
const ratesProvider = "anthropic"

// OtherUnitMark — пометка процента своей недели учётки, когда перевести его
// в неделю подписки за $100 нечем
const OtherUnitMark = "уч"

// Unit — перевод доли своей недели учётки в % недели подписки за $100.
// Scale 0 — перевода нет, Why — почему
type Unit struct {
	Scale float64
	Why   string
}

// OK — перевод есть
func (u Unit) OK() bool { return u.Scale > 0 }

// Pct — доля своей недели учётки в процентах недели подписки за $100; без
// перевода — как есть
func (u Unit) Pct(used float64) float64 {
	if !u.OK() {
		return used
	}
	return used * u.Scale
}

// Name — единица процента для текста
func (u Unit) Name() string {
	if !u.OK() {
		return "своей недели учётки"
	}
	return fmt.Sprintf("недели подписки за $%d", UnitPlanUSD)
}

// Percent — доля для текста, целым: «146%», без перевода — «73%уч»
func (u Unit) Percent(used float64) string {
	text := fmt.Sprintf("%.0f%%", u.Pct(used))
	if !u.OK() {
		text += OtherUnitMark
	}
	return text
}

// RatesFile — файл курсов подписок (~/.claude/improve/rates.tsv, его шапка):
// оттуда цена плана учёток Claude
func RatesFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home dir: %w", err)
	}
	return filepath.Join(home, ".claude", "improve", "rates.tsv"), nil
}

// PlanUnit — перевод для учёток хранилища: цена плана — из последней строки
// курсов, которую мерили на тарифе этих учёток (колонка tier, rateLimitTier).
// Какой замер курса действует, на цену не влияет: открытый замер без tier или
// строка другого тарифа её не меняет (пользователь 21.12, tl 0feabd7d:18524).
// Тарифы учёток разные, тариф не известен или его строк нет — перевода нет.
// Колонки tier нет — цена из действующей строки: сверить её не с чем
func (s *Store) PlanUnit(now time.Time) Unit {
	path, err := RatesFile()
	return s.planUnit(now, path, err)
}

// PlanUnitForHome reads rates from the hook request's home directory.
func (s *Store) PlanUnitForHome(now time.Time, home string) Unit {
	if home == "" {
		return s.planUnit(now, "", fmt.Errorf("home dir: $HOME is not defined"))
	}
	return s.planUnit(now, filepath.Join(home, ".claude", "improve", "rates.tsv"), nil)
}

func (s *Store) planUnit(now time.Time, path string, pathErr error) Unit {
	if s != nil && s.MixedTiers() {
		return Unit{Why: "тарифы учёток разные, общего перевода нет"}
	}
	if pathErr != nil {
		return Unit{Why: pathErr.Error()}
	}
	usd, err := planPrice(path, ratesProvider, s.Tier(), now)
	if err != nil {
		return Unit{Why: err.Error()}
	}
	return Unit{Scale: usd / UnitPlanUSD}
}

// planPrice — plan_usd_month последней строки поставщика с этим tier (при
// равных датах — последней в файле). Испорченная строка мешает, только если
// она и выбрана: строки задним числом не правятся, и старая порча не должна
// ломать перевод навсегда
func planPrice(path, provider, tier string, now time.Time) (float64, error) {
	table, err := rates.Read(path, now)
	if err != nil {
		return 0, fmt.Errorf("цены плана нет: %w", err)
	}
	if !table.HasColumn("plan_usd_month") {
		return 0, fmt.Errorf("цены плана нет: в шапке %s нет plan_usd_month", path)
	}
	if table.HasColumn("tier") {
		if tier == "" {
			return 0, errors.New("цены плана нет: тариф учёток не известен")
		}
		var own []rates.Rate
		for i := range table.Rows {
			if cell, _ := table.Rows[i].Cell("tier"); cell == tier {
				own = append(own, table.Rows[i])
			}
		}
		table.Rows = own
	}
	row, ok := table.Latest(provider, "")
	if !ok {
		if table.HasColumn("tier") {
			return 0, fmt.Errorf("цены плана нет: в %s нет строки %s, где тариф учёток %s", path, provider, tier)
		}
		return 0, fmt.Errorf("цены плана нет: в %s нет действующей строки %s", path, provider)
	}
	if row.InvalidPlan != nil {
		return 0, fmt.Errorf("цены плана нет: %w", row.InvalidPlan)
	}
	return row.PlanUSDMonth, nil
}
