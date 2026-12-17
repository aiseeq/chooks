package claimcheck

import (
	"context"
	"errors"
)

// Account — учётка codex, выбранная для вызова судьи
type Account struct {
	Name string
	// Home — каталог учётки (CODEX_HOME)
	Home string
}

// Picker — выбор учётки codex. Правило выбора и метки учёток — у worker
// (worker account pick, тикет claimcheck-account-single-1216): у хука своего
// порядка учёток нет
type Picker interface {
	// Pick — учётка на новый вызов
	Pick(ctx context.Context) (Account, error)
	// Out передаёт полный текст отказа модели на учётке name: выбор сам
	// решает, метить ли её, и отдаёт учётку на следующий вызов
	Out(ctx context.Context, name, why string) (Account, error)
}

var (
	// ErrNoAccount — годной учётки нет: вызов не делается
	ErrNoAccount = errors.New("no codex account available")
	// ErrPick — выбор учётки не удался (не «годной нет»): вызов не делается
	ErrPick = errors.New("codex account pick failed")
)
