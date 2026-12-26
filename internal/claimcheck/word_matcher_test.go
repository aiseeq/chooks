package claimcheck

import (
	"context"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Автомат поиска слов сверяется с поиском подстроки в лоб: короткий алфавит
// даёт слова внутри слов, общие начала и ссылки fail, а первый байт
// кириллицы — узел с таблицей детей
func TestWordMatcherMatchesSubstringSearch(t *testing.T) {
	rng := rand.New(rand.NewSource(1226))
	alphabets := [][]rune{[]rune("ab"), []rune("абв"), []rune("abcdefgh абвгдежз/.")}
	text := func(alphabet []rune, length int) string {
		out := make([]rune, length)
		for i := range out {
			out[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(out)
	}
	matches, overlaps := 0, 0
	for trial := range 600 {
		alphabet := alphabets[trial%len(alphabets)]
		var words []string
		for range rng.Intn(20) + 1 {
			words = append(words, text(alphabet, rng.Intn(4)+1))
		}
		slices.Sort(words)
		words = slices.Compact(words)
		line := text(alphabet, rng.Intn(60))
		var want []string
		positions := map[string]int{}
		for _, word := range words {
			at := strings.Index(line, word)
			if at < 0 {
				continue
			}
			if at > 0 {
				overlaps++
			}
			want = append(want, word)
			positions[word] = utf8.RuneCountInString(line[:at])
		}
		matches += len(want)

		matcher := newWordMatcher(words)
		found, err := matcher.wordsInLine(context.Background(), strings.ToUpper(line))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(found, want) {
			t.Fatalf("words %q in %q: got %q, want %q", words, line, found, want)
		}
		if found, err := matcher.containsAny(context.Background(), line); err != nil || found != (len(want) > 0) {
			t.Fatalf("words %q in %q: containsAny %v %v, want %v", words, line, found, err, len(want) > 0)
		}
		got := matcher.wordPositions(line)
		if len(got) != len(positions) {
			t.Fatalf("words %q in %q: positions %v, want %v", words, line, got, positions)
		}
		for word, at := range positions {
			if got[word] != at {
				t.Fatalf("words %q in %q: %q at %d, want %d", words, line, word, got[word], at)
			}
		}
		if visible := wordsVisibleInTool(Tool{Output: line, matcher: matcher}, words); !slices.Equal(visible, want) && len(want)+len(visible) > 0 {
			t.Fatalf("words %q in %q: visible %q, want %q", words, line, visible, want)
		}
	}
	if matches < 1000 || overlaps < 100 {
		t.Fatalf("random words cover too little: %d matches, %d not at the start", matches, overlaps)
	}
}
