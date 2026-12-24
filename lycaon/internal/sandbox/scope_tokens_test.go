package sandbox

import (
	"testing"
)

func TestValidScopeTokenValueRejectsUnsafe(t *testing.T) {
	unsafe := []string{
		"",
		"   ",
		"..",
		"a/b",
		`a\b`,
		"a*",
		"a?",
		"a[1]",
		"a]b",
	}
	for _, v := range unsafe {
		if ValidScopeTokenValue(v) {
			t.Fatalf("expected %q rejected", v)
		}
	}
}

func TestValidScopeTokenValueAcceptsSafe(t *testing.T) {
	safe := []string{
		"coordinator",
		"job-abc-123",
		"implementer",
		"worker_1",
		"a..b",
	}
	for _, v := range safe {
		if !ValidScopeTokenValue(v) {
			t.Fatalf("expected %q accepted", v)
		}
	}
}

func TestSubstituteScopeGlobsDropsUnsafeTokenPatterns(t *testing.T) {
	const stablePattern = "src/**"
	patterns := []string{
		"work/{job}/**",
		stablePattern,
	}
	tokens := ScopeTokens{Job: ".."}
	out := SubstituteScopeGlobs(patterns, tokens)
	if len(out) != 1 || out[0] != stablePattern {
		t.Fatalf("globs = %v want stable pattern only", out)
	}
}

func TestSubstituteScopeGlobsRejectsSelfGlobMeta(t *testing.T) {
	out := SubstituteScopeGlobs([]string{"work/{self}/**"}, ScopeTokens{Self: "a*b"})
	if len(out) != 0 {
		t.Fatalf("globs = %v want none", out)
	}
}

func TestSubstituteScopeGlobsExpandsJobToken(t *testing.T) {
	out := SubstituteScopeGlobs([]string{"work/{job}/**"}, ScopeTokens{Job: "job-1"})
	want := "work/job-1/**"
	if len(out) != 1 || out[0] != want {
		t.Fatalf("globs = %v want %q", out, want)
	}
}

func TestSubstituteScopeGlobsExpandsSelfToken(t *testing.T) {
	out := SubstituteScopeGlobs([]string{"agents/{self}/notes.md"}, ScopeTokens{Self: "path-explorer"})
	want := "agents/path-explorer/notes.md"
	if len(out) != 1 || out[0] != want {
		t.Fatalf("globs = %v want %q", out, want)
	}
}

func TestSubstituteScopeGlobsPassthroughWithoutTokens(t *testing.T) {
	patterns := []string{"src/**", "docs/**"}
	out := SubstituteScopeGlobs(patterns, ScopeTokens{})
	if len(out) != 2 {
		t.Fatalf("globs = %v", out)
	}
}

func TestSubstituteScopeGlobsSingleOpaqueSegment(t *testing.T) {
	for _, name := range []string{"{job}", "{self}", "a{job}b", "implementer", "worker_1", "v1..3", "agent a", "équipe"} {
		for _, other := range []string{"*", "..", "a/b", "replacement"} {
			for _, tokens := range []ScopeTokens{{Self: name, Job: other}, {Self: other, Job: name}} {
				variable := "{self}"
				if tokens.Job == name {
					variable = "{job}"
				}
				pattern := "work/" + variable + "/" + variable + "/**"
				globs := SubstituteScopeGlobs([]string{pattern}, tokens)
				if len(globs) != 1 || !matchesScopeGlob(globs, "work/"+name+"/"+name+"/file") || matchesScopeGlob(globs, "work/replacement/replacement/file") {
					t.Fatalf("%+v expanded %q into %v", tokens, pattern, globs)
				}
			}
		}
	}
	globs := SubstituteScopeGlobs([]string{"{self}/{job}/{self}"}, ScopeTokens{Self: "{job}", Job: "{self}"})
	if len(globs) != 1 || globs[0] != "{job}/{self}/{job}" {
		t.Fatalf("reinterpreted a token-shaped segment: %v", globs)
	}
	for _, invalid := range []string{".", "..", " / ", "a/b", "a\\b", " a", "a ", "a\x00b", "a\nb", "a\tb", "\x7f", "\u0085", "\xff", "*", "?", "[a]"} {
		for _, tokens := range []ScopeTokens{{Self: invalid, Job: "worker"}, {Self: "worker", Job: invalid}} {
			if got := SubstituteScopeGlobs([]string{"{self}/{job}/**"}, tokens); len(got) != 0 {
				t.Errorf("invalid segment %q admitted as %q", invalid, got)
			}
		}
	}
}
