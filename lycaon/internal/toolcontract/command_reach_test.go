package toolcontract

import "testing"

func TestHyphenatedCommandFormsInExcludesRetiredForms(t *testing.T) {
	corpus := "Retired `edit`, `replace-lines`, `jq-edit`, `code-rewrite`, `repo-map`, and `survey-repo` are undeclared."
	got := HyphenatedCommandFormsIn(corpus)
	if len(got) != 0 {
		t.Fatalf("HyphenatedCommandFormsIn(%q) = %v, want empty", corpus, got)
	}
}

func TestCommandLanguageReachableExcludesRetiredFormsEvenWithLegacyGrants(t *testing.T) {
	held := map[string]bool{
		"command":            true,
		ReachCommandMutation: true,
		"code_rewrite":       true,
		"edit":               true,
		"replace_lines":      true,
		"jq_edit":            true,
	}
	for _, active := range []string{"patch", "tee", "rm", "mkdir"} {
		if !CommandLanguageReachable(active, held) {
			t.Fatalf("active mutating form %q should be reachable with command mutation held", active)
		}
	}
	for _, retired := range []string{"edit", "replace-lines", "jq-edit", "code-rewrite", "summarize", "repo-map", "survey-repo", "outline"} {
		if CommandLanguageReachable(retired, held) {
			t.Fatalf("retired form %q must not be reachable in command language even with legacy grants", retired)
		}
	}
}

func TestCommandFormToolOfIgnoresRetiredForms(t *testing.T) {
	for _, name := range []string{"edit", "replace-lines", "jq-edit", "code-rewrite", "survey-repo", "repo-map", "summarize", "outline", "not-a-form"} {
		if got := CommandFormToolOf(name); got != "" {
			t.Fatalf("CommandFormToolOf(%q) = %q, want empty", name, got)
		}
	}
}

func TestCommandLanguageReachableMixedModeAndMutatingForms(t *testing.T) {
	readOnly := map[string]bool{"command": true}
	mutating := map[string]bool{"command": true, ReachCommandMutation: true}
	for _, form := range []string{"find", "sed", "yq", "patch"} {
		if !CommandLanguageReachable(form, readOnly) {
			t.Fatalf("%s has a read-only mode and must be reachable on read-only command surfaces", form)
		}
	}
	for _, form := range []string{"rm", "mkdir", "cp", "mv", "tee"} {
		if CommandLanguageReachable(form, readOnly) {
			t.Fatalf("%s requires mutation and must not be reachable on read-only command surfaces", form)
		}
		if !CommandLanguageReachable(form, mutating) {
			t.Fatalf("%s must be reachable when command mutation is held", form)
		}
	}

	// Concrete mixed-mode invocations distinguish read-only examples from mutating flags.
	readExamples := "Chain `find . -maxdepth 2 -type d`, `sed -n '1,20p' a.go`, `yq '.a.b' cfg.yaml`, `sort file.txt`, and `tar -tf archive.tar`."
	if got := MutatingMixedModeInvocationsIn(readExamples); len(got) != 0 {
		t.Fatalf("read-only mixed-mode examples flagged as mutating: %v", got)
	}
	mutatingExamples := "Avoid `sed -i 's/a/b/' a.go`, `find . -name '*.tmp' -delete`, `yq -i '.a = 1' cfg.yaml`, `sort -o out.txt in.txt`, and `tar -czf out.tgz .` on read-only surfaces."
	wantMutating := []string{"find", "sed", "sort", "tar", "yq"}
	gotMutating := MutatingMixedModeInvocationsIn(mutatingExamples)
	if len(gotMutating) != len(wantMutating) {
		t.Fatalf("MutatingMixedModeInvocationsIn = %v, want %v", gotMutating, wantMutating)
	}
	for i := range wantMutating {
		if gotMutating[i] != wantMutating[i] {
			t.Fatalf("MutatingMixedModeInvocationsIn[%d] = %q, want %q", i, gotMutating[i], wantMutating[i])
		}
	}
}

func TestCommandLanguageAdmitsIndexedSearchExamples(t *testing.T) {
	if !CommandLanguageAdmitsIndexedSearchExamples(map[string]bool{"command": true}) {
		t.Fatal("read-only command surface should admit indexed search examples")
	}
	if CommandLanguageAdmitsIndexedSearchExamples(map[string]bool{}) {
		t.Fatal("missing command tool must not admit indexed search examples")
	}
	for _, denied := range []string{"grep", "find"} {
		held := map[string]bool{"command": true, ReachCommandDeniedPrefix + denied: true}
		if CommandLanguageAdmitsIndexedSearchExamples(held) {
			t.Fatalf("denying policy identity %s must omit indexed search examples", denied)
		}
	}
}
