package naming

import (
	"context"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/prompts"
)

const maxSessionTitleRunes = 40

// NameSession derives a short session title from the first user message.
func NameSession(ctx context.Context, namer llm.UtilityNamer, firstUserMessage string) string {
	text := strings.TrimSpace(firstUserMessage)
	if text == "" {
		return ""
	}
	if llm.MockOnlyFromEnv() {
		return trimSessionTitle(text)
	}
	if namer == nil {
		return promptTitle(text)
	}
	system, err := prompts.RenderUtilityPrompt(ctx, guidance.UtilitySessionTitleSystemRef, nil)
	if err != nil {
		return promptTitle(text)
	}
	raw, err := namer.Name(ctx, system, text)
	if ctx.Err() != nil {
		return ""
	}
	if err == nil && usableTitle(raw) {
		return trimSessionTitle(raw)
	}
	return promptTitle(text)
}

func promptTitle(text string) string {
	return trimSessionTitle(strings.Join(strings.Fields(text), " "))
}

// Validate the whole response before trimming it to a display label.
func usableTitle(raw string) bool {
	candidate := strings.Trim(strings.TrimSpace(raw), `"'`)
	if strings.ContainsAny(candidate, "\r\n") || len([]rune(candidate)) > maxSessionTitleRunes ||
		strings.IndexFunc(candidate, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
		return false
	}
	folded := strings.ToLower(candidate)
	for _, prefix := range []string{"i ", "i'm ", "i’m ", "sorry", "as an ai", "here is ", "here's ", "here’s ", "sure,", "certainly,"} {
		if strings.HasPrefix(folded, prefix) {
			return false
		}
	}
	return true
}

func trimSessionTitle(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"'`)
	runes := []rune(s)
	if len(runes) > maxSessionTitleRunes {
		prefix := runes[:maxSessionTitleRunes]
		cut := len(prefix)
		for i := len(prefix) - 1; i >= 0; i-- {
			if unicode.IsSpace(prefix[i]) {
				cut = i
				break
			}
		}
		if cut > 0 {
			s = string(prefix[:cut])
		} else {
			s = string(prefix)
		}
	}
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	})
	return strings.TrimSpace(s)
}
