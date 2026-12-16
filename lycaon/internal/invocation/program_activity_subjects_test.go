package invocation

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestActivityInputBoundsAndScreenedValue(t *testing.T) {
	budget := &activityReadBudget{}
	raw := map[string]any{"command": "custom-helper", "cwd": strings.Repeat("x", 600), "path_targets": map[string]any{"read": []any{"safe/[REDACTED]"}}}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), budget, raw)
	testutil.FailErr(t, "encode screened fixture", err)
	declared, err := loadActivityDeclarations()
	testutil.FailErr(t, "load activity declarations", err)
	input := activityFixture("screened", "root", "command", "external", 0)
	value, err := activityArguments(t.Context(), []byte(reviewed.CanonicalArguments()), reviewed.ArgumentsDigest(), declared, input)
	testutil.FailErr(t, "read screened presentation", err)
	release()
	if len([]rune(stringArgument(value, "cwd"))) != 257 || activityPaths(value).Reads[0] != "safe/[REDACTED]" {
		t.Fatalf("bounded projection: %#v", value)
	}
	if budget.used != 0 {
		t.Fatal("input inspection leaked admission")
	}
	if _, err := activityArguments(t.Context(), []byte("[]"), "wrong", declared, input); err == nil {
		t.Fatal("accepted malformed input")
	}
	if _, err := budget.ReserveProgramState(context.Background(), 17<<20); err == nil {
		t.Fatal("accepted excessive state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := budget.ReserveProgramState(ctx, 1); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestActivitySubjectCarriesFocusAndBundle(t *testing.T) {
	summarize := activityFixture("sum", "root", "summarize", "summarize", 0)
	summarize.arguments["focus"] = "Explain the high-level architecture"
	if subject := activitySubject(withReads(summarize, "lycaon")); subject != "lycaon — Explain the high-level architecture" {
		t.Fatalf("summarize focus subject: %q", subject)
	}
	if subject := activitySubject(summarize); subject != "Explain the high-level architecture" {
		t.Fatalf("summarize focus-only subject: %q", subject)
	}
	if subject := activitySubject(withReads(activityFixture("sum2", "root", "summarize", "summarize", 0), "lycaon")); subject != "lycaon" {
		t.Fatalf("summarize reads-only subject: %q", subject)
	}
	task := activityFixture("sum3", "root", "summarize", "summarize", 0)
	task.arguments["task"] = "Summarize the diff"
	if subject := activitySubject(task); subject != "Summarize the diff" {
		t.Fatalf("summarize task subject: %q", subject)
	}
	survey := activityFixture("srv", "root", "survey_repo", "", 0)
	survey.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(withReads(survey, "lycaon")); subject != "lycaon · layout_overview" {
		t.Fatalf("survey bundle subject: %q", subject)
	}
	repoMap := activityFixture("map", "root", "command", "repo-map", 0)
	repoMap.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(withReads(repoMap, "lycaon")); subject != "lycaon · layout_overview" {
		t.Fatalf("repo-map bundle subject: %q", subject)
	}
	if subject := activitySubject(withReads(activityFixture("srv2", "root", "survey_repo", "", 0), "lycaon")); subject != "lycaon" {
		t.Fatalf("survey reads-only subject: %q", subject)
	}
	bundleOnly := activityFixture("srv3", "root", "survey_repo", "", 0)
	bundleOnly.arguments["bundle"] = "layout_overview"
	if subject := activitySubject(bundleOnly); subject != "layout_overview" {
		t.Fatalf("survey bundle-only subject: %q", subject)
	}
}

func TestDeclaredActivitySubjectsSurviveScreening(t *testing.T) {
	declared, err := loadActivityDeclarations()
	testutil.FailErr(t, "load activity declarations", err)
	raw := map[string]any{
		"path_targets": map[string]any{"read": []any{"project/source"}},
	}
	options := []any{map[string]any{"value_role": "query", "values": []any{"first"}}}
	var subjects []activityInput
	keys := map[string]bool{}
	collect := func(input activityInput) {
		input = withReads(input, "project/source")
		format := activityPresentationWith(declared, input).subject
		if format.Argument == "" {
			return
		}
		subjects = append(subjects, input)
		if !keys[format.Argument] {
			keys[format.Argument] = true
			raw[format.Argument] = "direct"
			options = append(options, map[string]any{"spellings": []any{"--" + format.Argument}, "values": []any{"option"}})
		}
		if format.Fallback != "" {
			keys[format.Fallback] = true
			raw[format.Fallback] = strings.Repeat("x", 600)
		}
	}
	for name := range declared.commands {
		collect(activityFixture(name, "root", name, name, 0))
	}
	for name := range declared.operations {
		collect(activityFixture(name, "root", name, "", 0))
	}
	if len(subjects) == 0 {
		t.Fatal("no activity subjects selected")
	}
	subjects = append(subjects, activityFixture("other", "root", "extension", "extension", 0))
	raw["options"] = append(options, map[string]any{"value_role": "pattern", "values": []any{"last"}})
	budget := &activityReadBudget{}
	reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), budget, raw)
	testutil.FailErr(t, "encode activity arguments", err)
	for _, input := range subjects {
		input.arguments, err = activityArguments(t.Context(), []byte(reviewed.CanonicalArguments()), reviewed.ArgumentsDigest(), declared, input)
		testutil.FailErr(t, "restore activity arguments", err)
		assertScreenedActivitySubject(t, declared, input, keys, raw)
	}
	release()
	if budget.used != 0 {
		t.Fatal("input inspection leaked admission")
	}
}

func assertScreenedActivitySubject(t *testing.T, declared activityDeclarations, input activityInput, keys map[string]bool, raw map[string]any) {
	t.Helper()
	displayActivityPaths(input.arguments, func(path string) string { return strings.TrimPrefix(path, "project/") })
	rule := activityPresentationWith(declared, input)
	want := "first"
	if rule.subject.Argument != "" {
		want = "source" + rule.subject.Separator + "option"
	}
	if got := activitySubjectForRule(input, rule); got != want {
		t.Fatalf("%s subject = %q, want %q", input.operation, got, want)
	}
	for key := range keys {
		_, kept := input.arguments[key]
		if kept != (key == rule.subject.Argument || key == rule.subject.Fallback) {
			t.Fatalf("%s unexpected projection for %q: %#v", input.operation, key, input.arguments)
		}
	}
	if fallback := rule.subject.Fallback; fallback != "" && input.arguments[fallback] != boundedActivityText(raw[fallback].(string)) {
		t.Fatalf("unbounded fallback: %#v", input.arguments)
	}
}
