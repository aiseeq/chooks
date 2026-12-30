package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestAnswerMarks(t *testing.T) {
	for answer, want := range map[string]string{
		"Готово: тест прошёл.": `{"checked":false,"draft":false,"marks":[],"texts":[],"verified":false}`,
		stopDraft:              `{"checked":false,"draft":true,"marks":[{"kind":"draft","to":"","checked":false}],"texts":[{"mark":0,"text":"Готово: тест прошёл.","block":""}],"verified":false}`,
		"**ТЕКСТ ПРОВЕРЕН.** Ивану:\n`Релиз завтра`\nПроверил: a123456789abcdef0": `{"checked":true,"draft":false,"marks":[{"kind":"fixed","to":"","checked":true}],"texts":[{"mark":0,"text":"Релиз завтра","block":"**ТЕКСТ ПРОВЕРЕН.** Ивану:\n` + "`Релиз завтра`" + `\nПроверил: a123456789abcdef0"}],"verified":true}`,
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
