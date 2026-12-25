package resultlanding

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestValidatePromoteSyntaxRejectsBrokenNewSource(t *testing.T) {
	issue := validatePromoteSyntax(context.Background(), []promoteMutation{{
		path: "new.py", targetExists: true, target: []byte("def broken(:\n    pass\n"),
	}}, nil)
	if issue == nil {
		t.Fatal("broken new source was promotable")
	}
	if issue.path != "new.py" {
		t.Fatalf("path = %q", issue.path)
	}
	data := issue.rejectData("job-1")
	if data["unhealthy_count"] != 1 || data["unhealthy_in_scope_count"] != 0 {
		t.Fatalf("counts = (%v, %v), want (1, 0)", data["unhealthy_count"], data["unhealthy_in_scope_count"])
	}
}

func TestValidatePromoteSyntaxAllowsUnsupportedAndCleanSource(t *testing.T) {
	plans := []promoteMutation{
		{path: "notes.txt", targetExists: true, target: []byte("free-form (( text")},
		{path: "main.go", targetExists: true, target: []byte("package main\n\nfunc main() {}\n")},
	}
	if issue := validatePromoteSyntax(context.Background(), plans, []string{"main.go"}); issue != nil {
		t.Fatalf("valid plans rejected: %+v", issue)
	}
}

func TestValidatePromoteSyntaxRequiresBrokenSourceToFinishClean(t *testing.T) {
	broken := []byte("package p\n\nfunc A( {\n\treturn 1\n}\n")
	issue := validatePromoteSyntax(context.Background(), []promoteMutation{{
		path: "a.go", originalExists: true, original: broken,
		targetExists: true, target: []byte("package p\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B( {\n"),
	}}, []string{"a.go"})
	if issue == nil {
		t.Fatal("partially repaired broken source was promotable")
	}
	if issue.change.Transition != syntaxhealth.TransitionFinalBroken {
		t.Fatalf("transition = %q want final_broken", issue.change.Transition)
	}
	if len(issue.broken) != 1 || issue.unhealthyInScopeCount != 1 {
		t.Fatalf("counts = (%d, %d), want (1, 1)", len(issue.broken), issue.unhealthyInScopeCount)
	}
}

func TestValidatePromoteSyntaxCountsEveryUnhealthyPathAndScopeMembership(t *testing.T) {
	brokenGo := []byte("package p\nfunc (\n")
	brokenPy := []byte("def broken(:\n    pass\n")
	cleanGo := []byte("package p\n\nfunc ok() {}\n")

	cases := []struct {
		name        string
		plans       []promoteMutation
		scopePaths  []string
		wantFirst   string
		wantCount   int
		wantInScope int
	}{
		{
			name: "single_out_of_scope",
			plans: []promoteMutation{
				{path: "src/ok.go", targetExists: true, target: cleanGo},
				{path: "build/gen.go", targetExists: true, target: brokenGo},
			},
			scopePaths:  []string{"src/**"},
			wantFirst:   "build/gen.go",
			wantCount:   1,
			wantInScope: 0,
		},
		{
			name: "single_in_scope",
			plans: []promoteMutation{
				{path: "src/broken.go", targetExists: true, target: brokenGo},
				{path: "build/ok.go", targetExists: true, target: cleanGo},
			},
			scopePaths:  []string{"src"},
			wantFirst:   "src/broken.go",
			wantCount:   1,
			wantInScope: 1,
		},
		{
			name: "many_none_in_scope",
			plans: []promoteMutation{
				{path: "build/a.go", targetExists: true, target: brokenGo},
				{path: "src/ok.go", targetExists: true, target: cleanGo},
				{path: "out/b.py", targetExists: true, target: brokenPy},
				{path: "vendor/c.go", targetExists: true, target: brokenGo},
			},
			scopePaths:  []string{"src/**"},
			wantFirst:   "build/a.go",
			wantCount:   3,
			wantInScope: 0,
		},
		{
			name: "many_some_in_scope",
			plans: []promoteMutation{
				{path: "build/a.go", targetExists: true, target: brokenGo},
				{path: "src/b.py", targetExists: true, target: brokenPy},
				{path: "src/sub/c.go", targetExists: true, target: brokenGo},
				{path: "other/d.go", targetExists: true, target: brokenGo},
				{path: "src/deleted.go", targetExists: false, target: brokenGo},
			},
			scopePaths:  []string{"src"},
			wantFirst:   "build/a.go",
			wantCount:   4,
			wantInScope: 2,
		},
		{
			name: "many_all_in_scope",
			plans: []promoteMutation{
				{path: "pkg/a.go", targetExists: true, target: brokenGo},
				{path: "pkg/b.py", targetExists: true, target: brokenPy},
				{path: "cmd/c.go", targetExists: true, target: brokenGo},
			},
			scopePaths:  []string{"pkg/**", "cmd/c.go"},
			wantFirst:   "pkg/a.go",
			wantCount:   3,
			wantInScope: 3,
		},
		{
			name: "duplicate_planned_writes_counted_once",
			plans: []promoteMutation{
				{path: "src/broken.go", targetExists: true, target: brokenGo},
				{path: "./src/broken.go", targetExists: true, target: brokenGo},
				{path: "build/gen.go", targetExists: true, target: brokenGo},
				{path: "build/gen.go", targetExists: true, target: brokenGo},
				{path: "src/broken.go", rootID: "root-b", targetExists: true, target: brokenGo},
			},
			scopePaths:  []string{"src"},
			wantFirst:   "src/broken.go",
			wantCount:   3,
			wantInScope: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue := validatePromoteSyntax(context.Background(), tc.plans, tc.scopePaths)
			if issue == nil {
				t.Fatal("expected syntax rejection, got nil")
			}
			if issue.path != tc.wantFirst {
				t.Fatalf("first path = %q, want %q", issue.path, tc.wantFirst)
			}
			data := issue.rejectData("job-k")
			if data["path"] != tc.wantFirst {
				t.Fatalf("rejectData path = %v, want %q", data["path"], tc.wantFirst)
			}
			if data["unhealthy_count"] != tc.wantCount {
				t.Fatalf("unhealthy_count = %v, want %d", data["unhealthy_count"], tc.wantCount)
			}
			if data["unhealthy_in_scope_count"] != tc.wantInScope {
				t.Fatalf("unhealthy_in_scope_count = %v, want %d", data["unhealthy_in_scope_count"], tc.wantInScope)
			}
		})
	}
}

func TestPromotionCancellationReportsFailureAndSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	issue := validatePromoteSyntax(ctx, []promoteMutation{{path: "main.go", targetExists: true, target: []byte("package main\n")}}, nil)
	if issue == nil {
		t.Fatal("canceled promotion was accepted")
	}
	data := issue.rejectData("job")
	if data["parse_reason"] != "canceled" || data["parse_phase"] != "merged" || data["parse_source_bytes"] != len("package main\n") {
		t.Fatalf("promotion lost parser cause: %+v", data)
	}
	if _, ok := data["parse_error"]; ok {
		t.Fatalf("cancellation misreported as syntax error: %+v", data)
	}
	if _, ok := data["unhealthy_count"]; ok {
		t.Fatalf("canceled scan must not emit partial unhealthy_count: %+v", data)
	}
	if _, ok := data["unhealthy_in_scope_count"]; ok {
		t.Fatalf("canceled scan must not emit partial unhealthy_in_scope_count: %+v", data)
	}
}

func TestValidatePromoteSyntaxHostFailureAndInterruptOverrideEarlierSyntaxError(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("LoadHintConfigStock: %v", err)
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	fmttr := guidance.NewStaticRejectFormatter(cfg)

	brokenGo := []byte("package p\nfunc (\n")
	cleanGo := []byte("package p\n\nfunc ok() {}\n")

	t.Run("syntax_error_then_host_timeout", func(t *testing.T) {
		plans := []promoteMutation{
			{path: "src/broken.go", targetExists: true, target: brokenGo},
			{path: "src/slow.go", targetExists: true, target: cleanGo},
			{path: "build/unexamined.go", targetExists: true, target: brokenGo},
		}
		eval := func(ctx context.Context, filename string, src []byte) syntaxhealth.Change {
			if filename == "src/slow.go" {
				return syntaxhealth.Change{
					Transition: syntaxhealth.TransitionParseIncomplete,
					After: syntaxhealth.Report{
						Language: "go",
						Status:   syntaxhealth.StatusIncomplete,
						Failure: &tsparse.Failure{
							Reason:      "timeout",
							Language:    "go",
							TimeoutMS:   30000,
							ElapsedMS:   30000,
							SourceBytes: len(src),
							Detail:      "go parsing stopped after 30000 ms",
						},
					},
				}
			}
			return syntaxhealth.EvaluateFinal(ctx, filename, src)
		}

		issue := validatePromoteSyntaxWith(context.Background(), plans, []string{"src"}, eval)
		if issue == nil {
			t.Fatal("expected rejection, got nil")
		}
		if got := []string{strings.Join(issue.broken, " "), strings.Join(issue.unchecked, " ")}; got[0] != "src/broken.go" || got[1] != "src/slow.go build/unexamined.go" {
			t.Fatalf("broken and unchecked files = %q", got)
		}
		data := issue.rejectData("job-mixed-timeout")
		if data["path"] != "src/slow.go" {
			t.Fatalf("path = %v, want src/slow.go (host timeout must not be masked by earlier syntax error)", data["path"])
		}
		if data["parse_syntax_error"] != false || data["parse_timed_out"] != true || data["parse_reason"] != "timeout" {
			t.Fatalf("expected timeout failure facts, got %+v", data)
		}
		if _, ok := data["unhealthy_count"]; ok {
			t.Fatalf("interrupted scan must not emit partial unhealthy_count: %+v", data)
		}
		if _, ok := data["unhealthy_in_scope_count"]; ok {
			t.Fatalf("interrupted scan must not emit partial unhealthy_in_scope_count: %+v", data)
		}
		rendered := toolrejection.FormatDecisionReject(policycode.OverlayPromoteSyntaxUnhealthy, data, fmttr).Error()
		if strings.Contains(rendered, "file(s) did not parse") {
			t.Fatalf("timeout rejection rendered partial syntax-count advice:\n%s", rendered)
		}
		if !strings.Contains(rendered, "validation_timeout_ms") {
			t.Fatalf("timeout rejection lost timeout remediation:\n%s", rendered)
		}
	})

	t.Run("syntax_error_then_host_parser_failure", func(t *testing.T) {
		plans := []promoteMutation{
			{path: "src/broken.go", targetExists: true, target: brokenGo},
			{path: "src/panic.go", targetExists: true, target: cleanGo},
			{path: "src/remaining.go", targetExists: true, target: brokenGo},
		}
		eval := func(ctx context.Context, filename string, src []byte) syntaxhealth.Change {
			if filename == "src/panic.go" {
				return syntaxhealth.Change{
					Transition: syntaxhealth.TransitionParseFailed,
					After: syntaxhealth.Report{
						Language: "go",
						Status:   syntaxhealth.StatusFailed,
						Failure: &tsparse.Failure{
							Reason:      "panic",
							Language:    "go",
							SourceBytes: len(src),
							Detail:      "parser panic: boom",
						},
					},
				}
			}
			return syntaxhealth.EvaluateFinal(ctx, filename, src)
		}

		issue := validatePromoteSyntaxWith(context.Background(), plans, []string{"src"}, eval)
		if issue == nil {
			t.Fatal("expected rejection, got nil")
		}
		data := issue.rejectData("job-mixed-panic")
		if data["path"] != "src/panic.go" {
			t.Fatalf("path = %v, want src/panic.go", data["path"])
		}
		if data["parse_syntax_error"] != false || data["parse_reason"] != "panic" {
			t.Fatalf("expected parser failure facts, got %+v", data)
		}
		if _, ok := data["unhealthy_count"]; ok {
			t.Fatalf("failed scan must not emit partial unhealthy_count: %+v", data)
		}
		rendered := toolrejection.FormatDecisionReject(policycode.OverlayPromoteSyntaxUnhealthy, data, fmttr).Error()
		if strings.Contains(rendered, "file(s) did not parse") {
			t.Fatalf("parser failure rejection rendered partial syntax-count advice:\n%s", rendered)
		}
		if !strings.Contains(rendered, "Host parser failure") {
			t.Fatalf("parser failure rejection lost host-failure cause:\n%s", rendered)
		}
	})

	t.Run("syntax_error_then_mid_scan_cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		plans := []promoteMutation{
			{path: "src/broken.go", targetExists: true, target: brokenGo},
			{path: "build/next.go", targetExists: true, target: brokenGo},
			{path: "build/unexamined.go", targetExists: true, target: brokenGo},
		}
		examined := 0
		eval := func(ctx context.Context, filename string, src []byte) syntaxhealth.Change {
			examined++
			change := syntaxhealth.EvaluateFinal(ctx, filename, src)
			if filename == "src/broken.go" {
				cancel()
			}
			return change
		}

		issue := validatePromoteSyntaxWith(ctx, plans, []string{"src"}, eval)
		if issue == nil {
			t.Fatal("expected rejection, got nil")
		}
		if examined != 2 {
			t.Fatalf("examined = %d, want 2 (stop on cancellation without spinning remaining plans)", examined)
		}
		data := issue.rejectData("job-mixed-cancel")
		if data["path"] != "build/next.go" {
			t.Fatalf("path = %v, want build/next.go", data["path"])
		}
		if data["parse_syntax_error"] != false || data["parse_canceled"] != true || data["parse_reason"] != "canceled" {
			t.Fatalf("expected cancellation failure facts, got %+v", data)
		}
		if _, ok := data["unhealthy_count"]; ok {
			t.Fatalf("canceled scan must not emit partial unhealthy_count: %+v", data)
		}
		rendered := toolrejection.FormatDecisionReject(policycode.OverlayPromoteSyntaxUnhealthy, data, fmttr).Error()
		if strings.Contains(rendered, "file(s) did not parse") {
			t.Fatalf("canceled rejection rendered partial syntax-count advice:\n%s", rendered)
		}
		if !strings.Contains(rendered, "cancellation") {
			t.Fatalf("canceled rejection lost cancellation guidance:\n%s", rendered)
		}
	})
}

func TestPathInSuggestedScopeMatchesDirectoryAndGlobPatterns(t *testing.T) {
	cases := []struct {
		name       string
		scopePaths []string
		path       string
		want       bool
	}{
		{name: "dir_bare", scopePaths: []string{"src"}, path: "src/a.go", want: true},
		{name: "dir_trailing_slash", scopePaths: []string{"src/"}, path: "src/sub/a.go", want: true},
		{name: "dir_dot_slash", scopePaths: []string{"./src/"}, path: "src/a.go", want: true},
		{name: "dir_prefix_boundary", scopePaths: []string{"src/foo"}, path: "src/foobar/a.go", want: false},
		{name: "exact_file", scopePaths: []string{"src/a.go"}, path: "src/a.go", want: true},
		{name: "glob_star_same_dir", scopePaths: []string{"src/*.go"}, path: "src/a.go", want: true},
		{name: "glob_star_nested_miss", scopePaths: []string{"src/*.go"}, path: "src/sub/a.go", want: false},
		{name: "glob_doublestar_nested", scopePaths: []string{"src/**"}, path: "src/sub/deep/a.go", want: true},
		{name: "glob_doublestar_middle_zero", scopePaths: []string{"src/**/test/*.go"}, path: "src/test/a.go", want: true},
		{name: "glob_doublestar_middle_many", scopePaths: []string{"src/**/test/*.go"}, path: "src/a/b/test/a.go", want: true},
		{name: "empty_scope", scopePaths: nil, path: "src/a.go", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathInSuggestedScope(tc.path, tc.scopePaths); got != tc.want {
				t.Fatalf("pathInSuggestedScope(%q, %v) = %v, want %v", tc.path, tc.scopePaths, got, tc.want)
			}
		})
	}
}

func TestPromotionSyntaxOverrideIsExplicit(t *testing.T) {
	plans := []promoteMutation{{path: "a.go", targetExists: true, target: []byte("package p\nfunc (")}}
	ctx := syntaxhealth.WithOverride(context.Background(), "compiler-verified parser mismatch")
	if issue := validatePromoteSyntax(ctx, plans, nil); issue != nil {
		t.Fatalf("explicit promotion override rejected: %+v", issue)
	}
	if issue := validatePromoteSyntax(context.Background(), plans, nil); issue == nil {
		t.Fatal("override leaked into subsequent promotion")
	}
}

func TestUniquePromotePlanKeyFallbackAndRenderedSyntaxRefusal(t *testing.T) {
	if got := uniquePromotePlanKey(promoteMutation{path: " . "}); got != "\x00." {
		t.Fatalf("uniquePromotePlanKey fallback = %q, want %q", got, "\x00.")
	}
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("LoadHintConfigStock: %v", err)
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	fmttr := guidance.NewStaticRejectFormatter(cfg)

	brokenGo := []byte("package p\nfunc (\n")
	plans := []promoteMutation{
		{path: "build/a.go", targetExists: true, target: brokenGo},
		{path: "src/b.go", targetExists: true, target: brokenGo},
		{path: "gen/c.go", targetExists: true, target: brokenGo},
	}
	issue := validatePromoteSyntax(context.Background(), plans, []string{"src"})
	if issue == nil {
		t.Fatal("expected syntax refusal, got nil")
	}
	data := issue.rejectData("job-render")
	if got, _ := data["unhealthy_count"].(int); got != 3 {
		t.Fatalf("rejectData unhealthy_count = %#v, want 3", data["unhealthy_count"])
	}
	if got, _ := data["unhealthy_in_scope_count"].(int); got != 1 {
		t.Fatalf("rejectData unhealthy_in_scope_count = %#v, want 1", data["unhealthy_in_scope_count"])
	}
	if rendered := toolrejection.FormatDecisionReject(policycode.OverlayPromoteSyntaxUnhealthy, data, fmttr).Error(); rendered == "" {
		t.Fatal("expected non-empty rendered syntax refusal")
	}
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	if err != nil {
		t.Fatalf("oar.NewLoader: %v", err)
	}
	rules, err := loader.LoadEffectivePolicy()
	if err != nil {
		t.Fatalf("loader.LoadEffectivePolicy: %v", err)
	}
	rule, ok := rules.Get(policycode.OverlayPromoteSyntaxUnhealthy.String())
	if !ok || rule == nil {
		t.Fatalf("stock OAR rules missing %s", policycode.OverlayPromoteSyntaxUnhealthy.String())
	}
	gcOffered := oar.NewGuardContext()
	gcOffered.Anchor = oar.AnchorToolRejected
	gcOffered.Reach = toolreach.Offered([]string{"promote_overlay"})
	gcOffered.PutRejectData(policycode.OverlayPromoteSyntaxUnhealthy.String(), data)
	offeredSteps := oar.ResolveNextSteps(t.Context(), rule, gcOffered)
	if offeredSteps.Err != nil {
		t.Fatalf("ResolveNextSteps (offered, syntax_error): unexpected error: %v", offeredSteps.Err)
	}
	if len(offeredSteps.Calls) != 1 || offeredSteps.Calls[0].Tool != "promote_overlay" {
		t.Fatalf("ResolveNextSteps (offered, syntax_error) Calls = %+v, want single promote_overlay call", offeredSteps.Calls)
	}
	gcReadOnly := oar.NewGuardContext()
	gcReadOnly.Anchor = oar.AnchorToolRejected
	gcReadOnly.Reach = toolreach.Offered(nil)
	gcReadOnly.PutRejectData(policycode.OverlayPromoteSyntaxUnhealthy.String(), data)
	readOnlySteps := oar.ResolveNextSteps(t.Context(), rule, gcReadOnly)
	if readOnlySteps.Err != nil {
		t.Fatalf("ResolveNextSteps (unreachable, syntax_error): unexpected error: %v", readOnlySteps.Err)
	}
	if len(readOnlySteps.Calls) != 0 {
		t.Fatalf("ResolveNextSteps (unreachable, syntax_error) Calls = %+v, want none", readOnlySteps.Calls)
	}
	gcTimeout := oar.NewGuardContext()
	gcTimeout.Anchor = oar.AnchorToolRejected
	gcTimeout.Reach = toolreach.Offered([]string{"promote_overlay"})
	gcTimeout.PutRejectData(policycode.OverlayPromoteSyntaxUnhealthy.String(), map[string]any{
		"path":               "src/b.go",
		"parse_syntax_error": false,
		"parse_timed_out":    true,
		"parse_reason":       "timeout",
		"parse_phase":        "merged",
	})
	timeoutSteps := oar.ResolveNextSteps(t.Context(), rule, gcTimeout)
	if timeoutSteps.Err != nil {
		t.Fatalf("ResolveNextSteps (offered, timeout): unexpected error: %v", timeoutSteps.Err)
	}
	if len(timeoutSteps.Calls) != 0 {
		t.Fatalf("ResolveNextSteps (offered, timeout) Calls = %+v, want none", timeoutSteps.Calls)
	}
}

// Files are parsed side by side, and the answer is the one that parsing them in turn gives.
func TestFilesAreParsedSideBySide(t *testing.T) {
	var plans []promoteMutation
	for i := range 12 {
		plans = append(plans, promoteMutation{path: fmt.Sprintf("f%02d.go", i), targetExists: true})
	}
	paths := func(plans []promoteMutation) (out []string) {
		for _, plan := range plans {
			out = append(out, plan.path)
		}
		return out
	}
	for at, stops := range plans {
		synctest.Test(t, func(t *testing.T) {
			second := make(chan struct{})
			var begun atomic.Int32
			issue := validatePromoteSyntaxWith(t.Context(), plans, nil, func(_ context.Context, file string, _ []byte) syntaxhealth.Change {
				if begun.Add(1) == 2 {
					close(second)
				}
				<-second
				if file == stops.path {
					return syntaxhealth.Change{Transition: syntaxhealth.TransitionParseIncomplete, After: syntaxhealth.Report{Failure: &tsparse.Failure{}}}
				}
				return syntaxhealth.Change{Transition: syntaxhealth.TransitionFinalBroken}
			})
			if issue == nil || issue.path != stops.path || !slices.Equal(issue.broken, paths(plans[:at])) || !slices.Equal(issue.unchecked, paths(plans[at:])) {
				t.Errorf("with %s unfinished: %+v", stops.path, issue)
			}
		})
	}
}
