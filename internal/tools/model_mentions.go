package tools

import (
	"regexp"
	"sync"
)

// Модель в тексте команды, которую не разобрала оболочка (textModelCandidates)
var (
	longModelMentionPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)--model(?:\s*=\s*|\s+)["']?([^\s"';&|]+)`) })
	// -m сразу за именем (codex -m x) или через слова (codex exec -m x)
	shortModelMentionPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(?:^|[\s;&|(])(?:claude|codex|opencode)(?:\s[^\n;&|]{0,160}?)?\s-m\s+["']?([^\s"';&|]+)`)
	})
)
