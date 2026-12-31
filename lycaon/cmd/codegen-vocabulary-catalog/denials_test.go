package main

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const validDenials = `default_hint: see docs
terms:
  - id: legacy_term
    hint: new_term
    argument_hint: new_term:{argument}
patterns:
  - pattern: ^old_([a-z]+)$
    hint: new_${1}
  - pattern: ^(gone_a|gone_b)$
`

// Each mutation breaks one declared rule of the denial catalog; every one is refused.
func TestParseDenialsRefusesEveryBrokenRule(t *testing.T) {
	if _, err := parseDenials([]byte(validDenials)); err != nil {
		t.Fatalf("valid catalog refused: %v", err)
	}
	mutations := map[string][2]string{
		"unknown key":                  {"default_hint: see docs", "default_hint: see docs\nextra: 1"},
		"missing default hint":         {"default_hint: see docs", "default_hint: \"\""},
		"unanchored pattern":           {"^old_([a-z]+)$", "old_([a-z]+)"},
		"half anchored alternatives":   {"^(gone_a|gone_b)$", "^gone_a|gone_b$"},
		"invalid pattern":              {"^old_([a-z]+)$", "^old_([a-z]+$"},
		"id with argument":             {"id: legacy_term", "id: legacy_term:x"},
		"empty id":                     {"id: legacy_term", "id: \"\""},
		"term without hint":            {"    hint: new_term\n", ""},
		"argument hint without slot":   {"new_term:{argument}", "new_term:x"},
		"term also matched by pattern": {"id: legacy_term", "id: old_abc"},
	}
	for name, m := range mutations {
		broken := strings.Replace(validDenials, m[0], m[1], 1)
		if broken == validDenials {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if _, err := parseDenials([]byte(broken)); err == nil {
			t.Errorf("%s: refused nothing", name)
		}
	}
	duplicate := strings.Replace(validDenials, "patterns:", "  - id: legacy_term\n    hint: again\npatterns:", 1)
	if _, err := parseDenials([]byte(duplicate)); err == nil {
		t.Error("duplicate term refused nothing")
	}
}

func TestRenderDenialsJoinsRetiredSuccessorsAndRefusesOverlap(t *testing.T) {
	catalog, err := parseDenials([]byte(validDenials))
	testutil.FailErr(t, "parseDenials failed", err)
	body, err := renderDenials(catalog, map[string][]string{"retired_term": {"a", "b"}})
	testutil.FailErr(t, "renderDenials failed", err)
	if !strings.Contains(body, `"retired_term": {Hint: "a or b"}`) || !strings.Contains(body, `ArgumentHint: "new_term:{argument}"`) {
		t.Fatalf("rendered table lacks declared entries:\n%s", body)
	}
	if _, err := renderDenials(catalog, map[string][]string{"legacy_term": {"x"}}); err == nil {
		t.Error("term declared in both sources was not refused")
	}
}
