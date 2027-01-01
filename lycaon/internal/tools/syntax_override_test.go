package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestSyntaxOverrideIsExplicitAndInvocationScoped(t *testing.T) {
	ctx, err := WithSyntaxOverride(context.Background(), map[string]any{"syntax_override_reason": "  verified with the language compiler  "})
	testutil.FailErr(t, "decode override", err)
	if reason, _ := syntaxhealth.Overridden(ctx); reason != "verified with the language compiler" {
		t.Fatalf("reason was not preserved: %q", reason)
	}
	next, err := WithSyntaxOverride(ctx, nil)
	testutil.FailErr(t, "decode next invocation", err)
	if reason, _ := syntaxhealth.Overridden(next); reason != "" {
		t.Fatal("override leaked into another invocation")
	}
	for _, reason := range []any{nil, true, "", " \n\t", strings.Repeat("x", 1025), strings.Repeat(" ", 1024) + "x"} {
		_, err := WithSyntaxOverride(context.Background(), map[string]any{"syntax_override_reason": reason})
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("invalid reason %T accepted: %v", reason, err)
		}
	}
}

func TestSyntaxOverrideReportsReasonAndPaths(t *testing.T) {
	ctx := syntaxhealth.WithOverride(context.Background(), "compiler accepts this source")
	tc := ToolContext{
		Effects: InvocationEffects{Out: &ToolInvocationOut{}},
	}
	for _, path := range []string{"a.swift", "b.swift", "refused.swift"} {
		syntaxhealth.EvaluateFinal(ctx, path, []byte("func ("))
	}
	syntaxhealth.EvaluateFinal(ctx, "sound.swift", []byte("let a = 1\n"))
	ReportSyntaxOverride(ctx, tc, "sound.swift")
	if tc.Effects.Out.Facts.HasCode(policycode.SyntaxCheckOverridden) {
		t.Fatal("a file that passed the check was reported")
	}
	ReportSyntaxOverride(ctx, tc, "a.swift", "sound.swift", "b.swift")
	if !tc.Effects.Out.Facts.HasCode(policycode.SyntaxCheckOverridden) {
		t.Fatal("successful override was not recorded")
	}
	fb := tc.Effects.Out.Facts.FeedbackFor(policycode.SyntaxCheckOverridden)
	details := fb.Details
	paths, ok := details["paths"].([]string)
	if details["syntax_override_reason"] != "compiler accepts this source" ||
		details["path"] != "a.swift" ||
		!ok || !slices.Equal(paths, []string{"a.swift", "b.swift"}) {
		t.Fatalf("override facts incomplete: %+v", details)
	}
	if fb.Subject == nil || fb.Subject.Kind != "path" || fb.Subject.ID != "a.swift" {
		t.Fatalf("override subject = %+v, want path/a.swift", fb.Subject)
	}
}
