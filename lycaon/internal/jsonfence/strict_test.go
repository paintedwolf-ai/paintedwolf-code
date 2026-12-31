package jsonfence_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/jsonfence"
)

func TestParseStrict(t *testing.T) {
	t.Parallel()

	const envelope = `{"k":1}`
	decode := func(candidate string) (string, bool) {
		if candidate == envelope {
			return candidate, true
		}
		return "", false
	}

	for _, content := range []string{
		envelope,
		"```json\n" + envelope + "\n```",
		"```json\n\n" + envelope + "\n```",
		"```\n" + envelope + "\n```",
		"```JSON\n" + envelope + "\n```",
		"``` json\n" + envelope + "\n```",
	} {
		if got, ok := jsonfence.ParseStrict(content, decode); !ok || got != envelope {
			t.Errorf("ParseStrict(%q) = %q, ok=%v", content, got, ok)
		}
	}
	if _, ok := jsonfence.ParseStrict("intro\n"+envelope, decode); ok {
		t.Fatal("hybrid content must not parse strict")
	}
	if _, ok := jsonfence.ParseStrict("```json\n"+envelope+"\n```\n```json\n"+envelope+"\n```", decode); ok {
		t.Fatal("two adjacent equal fenced blocks must not parse strict")
	}
	if _, ok := jsonfence.ParseStrict("```json\n"+envelope+"\n```\n\n```json\n"+envelope+"\n```", decode); ok {
		t.Fatal("two equal fenced blocks must not parse strict")
	}
	if _, ok := jsonfence.ParseStrict("```json\n"+envelope+"\n```\n\n```json\n{\"k\":2}\n```", decode); ok {
		t.Fatal("two different fenced blocks must not parse strict")
	}

	const withBackticks = `{"fact":"container ` + "```" + ` exited 127"}`
	if got, ok := jsonfence.ParseStrict("```json\n"+withBackticks+"\n```", func(c string) (string, bool) { return c, true }); !ok || got != withBackticks {
		t.Fatalf("ParseStrict with interior triple backticks = %q, ok=%v, want %q", got, ok, withBackticks)
	}

	for _, invalid := range []string{
		envelope + " " + envelope,
		"```json\n" + envelope + " " + envelope + "\n```",
		"```json\n" + envelope + "\n```\n\n```json\n{\"k\":2}\n```",
	} {
		called := false
		if _, ok := jsonfence.ParseStrict(invalid, func(c string) (string, bool) {
			called = true
			return c, true
		}); ok || called {
			t.Fatalf("ParseStrict invoked permissive callback on invalid input %q (ok=%v called=%v)", invalid, ok, called)
		}
	}
}
