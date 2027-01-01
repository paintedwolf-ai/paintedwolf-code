package pongoplain_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/pongoplain"
)

func TestInlineIncludesRendersLikeTheIncludedText(t *testing.T) {
	texts := map[string]string{
		"partials/outer.md": `[{% include "partials/inner.md" with name=who %}]`,
		"partials/inner.md": "{{ name }}{{ shared }}",
		"partials/loop.md":  `{% include "partials/loop.md" %}`,
	}
	read := func(ref string) (string, bool) { text, ok := texts[ref]; return text, ok }

	text, err := pongoplain.InlineIncludes(`{% include "partials/outer.md" with who="a" %}-{% include "partials/inner.md" %}{{ who }}`, read)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pongoplain.Execute(t.Context(), tpl, map[string]any{"shared": "!"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "[a!]-!" {
		t.Errorf("rendered %q, want the texts in place with their own bindings", got)
	}

	if _, err := pongoplain.InlineIncludes(texts["partials/loop.md"], read); !errors.Is(err, pongoplain.ErrComposition) {
		t.Errorf("an include of itself: %v, want ErrComposition", err)
	}
	unknown, err := pongoplain.InlineIncludes(`{% include "partials/none.md" %}`, read)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pongoplain.Compile(unknown); err == nil {
		t.Error("an unknown include compiled in an isolated template")
	}
}
