package questioncheck

import (
	"fmt"

	"github.com/aiseeq/akit/v2/models"
	"github.com/aiseeq/akit/v2/oneshot"
)

// NewCLIJudge собирает судью по имени модели, сверяя его со списком одобренных
// (models.ApprovedPath: MODELS_APPROVED или ~/.config/models/approved)
func NewCLIJudge(name, effort, dir string) (CLIJudge, error) {
	path, err := models.ApprovedPath()
	if err != nil {
		return CLIJudge{}, fmt.Errorf("judge %s: %w", name, err)
	}
	return NewCLIJudgeFromPath(name, effort, dir, path)
}

// NewCLIJudgeFromPath reads the approved models list belonging to a request.
func NewCLIJudgeFromPath(name, effort, dir, path string) (CLIJudge, error) {
	list, err := models.ReadApproved(path)
	if err != nil {
		return CLIJudge{}, fmt.Errorf("judge %s: %w", name, err)
	}
	_, ok, err := models.FindApprovedByName(path, list, name)
	if err != nil {
		return CLIJudge{}, fmt.Errorf("judge %s: %w", name, err)
	}
	if !ok {
		return CLIJudge{}, fmt.Errorf("model %q is not in %s", name, path)
	}
	// не ниже high: пользователь 22.11 (tl 27d21ddd:21210) «Ни одну из моделей
	// нельзя использовать менее чем на high»
	if err := oneshot.CheckEffort(effort); err != nil {
		return CLIJudge{}, fmt.Errorf("effort %q: %w", effort, err)
	}
	return CLIJudge{Name: name, Approved: path, Effort: effort, Dir: dir}, nil
}
