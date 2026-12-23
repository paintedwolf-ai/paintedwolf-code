package vocabulary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp/syntax"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func retiredWorkflowTerms(t *testing.T) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas", "agent-public-retirements.json"))
	testutil.FailErr(t, "read retirements", err)
	var doc struct {
		Vocabularies struct {
			WorkflowTerms map[string][]string `json:"workflow_terms"`
		} `json:"vocabularies"`
	}
	testutil.FailErr(t, "decode retirements", json.Unmarshal(data, &doc))
	return doc.Vocabularies.WorkflowTerms
}

func TestEveryDeclaredTermIsDeniedWithItsHint(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "internal", "vocabulary", "denied_terms.yaml"))
	testutil.FailErr(t, "read denials", err)
	var catalog struct {
		DefaultHint string `yaml:"default_hint"`
		Terms       []struct {
			ID           string `yaml:"id"`
			Hint         string `yaml:"hint"`
			ArgumentHint string `yaml:"argument_hint"`
		} `yaml:"terms"`
	}
	testutil.FailErr(t, "decode denials", yaml.Unmarshal(data, &catalog))
	if len(catalog.Terms) == 0 {
		t.Fatal("no denied terms")
	}
	for _, term := range catalog.Terms {
		if !IsForbidden(term.ID) || !IsForbidden(term.ID+":argument") {
			t.Errorf("%s is not denied", term.ID)
		}
		if got := ReplacementHint(term.ID); got != term.Hint {
			t.Errorf("%s hint = %q, want %q", term.ID, got, term.Hint)
		}
		want := term.Hint
		if term.ArgumentHint != "" {
			want = strings.ReplaceAll(term.ArgumentHint, "{argument}", "argument")
		}
		if got := ForbiddenPredicateReplacementHint(term.ID + ":argument"); got != want {
			t.Errorf("%s:argument hint = %q, want %q", term.ID, got, want)
		}
	}
}

func TestEveryRetiredWorkflowTermIsDeniedWithItsSuccessors(t *testing.T) {
	retired := retiredWorkflowTerms(t)
	if len(retired) == 0 {
		t.Fatal("no retired workflow terms")
	}
	for term, successors := range retired {
		if !IsForbidden(term) {
			t.Errorf("retired %s is not denied", term)
		}
		if got, want := ForbiddenPredicateReplacementHint(term), strings.Join(successors, " or "); got != want {
			t.Errorf("%s hint = %q, want %q", term, got, want)
		}
	}
}

// shortestMatch builds the shortest string the parsed pattern accepts.
func shortestMatch(t *testing.T, re *syntax.Regexp) string {
	t.Helper()
	switch re.Op {
	case syntax.OpLiteral:
		return string(re.Rune)
	case syntax.OpCharClass:
		return string(re.Rune[0])
	case syntax.OpCapture, syntax.OpPlus:
		return shortestMatch(t, re.Sub[0])
	case syntax.OpRepeat:
		return strings.Repeat(shortestMatch(t, re.Sub[0]), re.Min)
	case syntax.OpStar, syntax.OpQuest, syntax.OpBeginText, syntax.OpEndText, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpEmptyMatch:
		return ""
	case syntax.OpConcat:
		var b strings.Builder
		for _, sub := range re.Sub {
			b.WriteString(shortestMatch(t, sub))
		}
		return b.String()
	case syntax.OpAlternate:
		return shortestMatch(t, re.Sub[0])
	case syntax.OpAnyCharNotNL, syntax.OpAnyChar:
		return "a"
	case syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return ""
	case syntax.OpNoMatch:
		t.Fatal("pattern accepts no string")
	}
	t.Fatalf("pattern op %v has no sample", re.Op)
	return ""
}

func TestEveryDeniedPatternDeniesWithItsHint(t *testing.T) {
	if len(deniedPatterns) == 0 {
		t.Fatal("no denied patterns")
	}
	for _, p := range deniedPatterns {
		parsed, err := syntax.Parse(p.Pattern.String(), syntax.Perl)
		testutil.FailErr(t, "parse pattern", err)
		name := shortestMatch(t, parsed.Simplify())
		if !p.Pattern.MatchString(name) {
			t.Fatalf("%s sample %q does not match", p.Pattern, name)
		}
		if !IsForbidden(name) {
			t.Errorf("%s: %q is not denied", p.Pattern, name)
		}
		want := defaultDenialHint
		if p.Hint != "" {
			want = p.Pattern.ReplaceAllString(name, p.Hint)
		}
		if got := ReplacementHint(name); got != want {
			t.Errorf("%s: %q hint = %q, want %q", p.Pattern, name, got, want)
		}
	}
}

func TestNoDeclaredVocabularyTermIsDenied(t *testing.T) {
	for id := range declarations {
		if IsForbidden(strings.TrimSuffix(id, ":*")) {
			t.Errorf("declared vocabulary term %s is denied", id)
		}
	}
}

func TestUndeniedNamesGetNoPredicateHint(t *testing.T) {
	for id := range declarations {
		if got := ForbiddenPredicateReplacementHint(id); got != "" {
			t.Errorf("%s hint = %q, want none", id, got)
		}
	}
	if IsForbidden("") || ReplacementHint("") != defaultDenialHint {
		t.Error("empty name must not be denied and takes the default hint")
	}
}
