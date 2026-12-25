package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestAnswerMarks(t *testing.T) {
	for answer, want := range map[string]string{
		"Готово: тест прошёл.": `{"checked":false,"draft":false,"verified":false}`,
		stopDraft:              `{"checked":false,"draft":true,"verified":false}`,
		"**ТЕКСТ ПРОВЕРЕН.** Ивану:\n`Релиз завтра`\nПроверил: a07277f212cc98040": `{"checked":true,"draft":false,"verified":true}`,
	} {
		var out bytes.Buffer
		cmd := newAnswerMarksCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--", answer})
		if err := cmd.Execute(); err != nil || strings.TrimSpace(out.String()) != want {
			t.Errorf("%q: %q, err %v, want %s", answer, out.String(), err, want)
		}
	}
}
