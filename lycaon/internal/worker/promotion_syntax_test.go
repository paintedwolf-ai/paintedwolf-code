package worker

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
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
	if issue.unhealthyCount != 1 || issue.unhealthyInScopeCount != 1 {
		t.Fatalf("counts = (%d, %d), want (1, 1)", issue.unhealthyCount, issue.unhealthyInScopeCount)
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
