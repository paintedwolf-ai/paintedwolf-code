package algo

import (
	"testing"

	"github.com/junegunn/fzf/src/util"
)

// The upstream tests read these scores of the default scheme.
var (
	bonusBoundaryWhite     = defaultScheme.bonusBoundaryWhite
	bonusBoundaryDelimiter = defaultScheme.bonusBoundaryDelimiter
)

// Init decides what the package-level functions score with and leaves every
// scheme a host already holds as it was.
func TestInitSelectsTheSchemeOfThePackageFunctions(t *testing.T) {
	defer Init("default")
	text := util.ToChars([]byte("a b/b"))
	score := func(match Algo) Result {
		result, _ := match(false, false, false, &text, []rune("b"), false, nil)
		return result
	}
	held := map[string]Result{}
	for _, name := range []string{"default", "path", "history"} {
		held[name] = score(SchemeByName(name).FuzzyMatchV2)
	}
	if held["default"] == held["history"] {
		t.Fatalf("the text does not tell the schemes apart: %v", held)
	}
	for _, name := range []string{"path", "history", "default"} {
		if !Init(name) {
			t.Fatalf("Init(%q) refused", name)
		}
		if got := score(FuzzyMatchV2); got != held[name] {
			t.Errorf("after Init(%q): %v, want %v", name, got, held[name])
		}
		for other, want := range held {
			if got := score(SchemeByName(other).FuzzyMatchV2); got != want {
				t.Errorf("Init(%q) changed %s: %v, want %v", name, other, got, want)
			}
		}
	}
	if Init("unknown") || Selected() != defaultScheme {
		t.Error("an unknown scheme was selected")
	}
}
