package tools

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// SyntaxOverrideField is the call argument that accepts files the syntax check refuses.
const SyntaxOverrideField = "syntax_override_reason"

// WithSyntaxOverride applies the call's reason to every file the call writes.
func WithSyntaxOverride(ctx context.Context, args map[string]any) (context.Context, error) {
	raw, present := args[SyntaxOverrideField]
	if !present {
		return syntaxhealth.WithOverride(ctx, ""), nil
	}
	reason, ok := raw.(string)
	if !ok || strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > 1024 {
		return ctx, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"field": SyntaxOverrideField, "reason": "syntax_override_reason must contain 1 to 1024 nonblank characters"})
	}
	return syntaxhealth.WithOverride(ctx, strings.TrimSpace(reason)), nil
}

// ReportSyntaxOverride names those of the written files that the check refused
// and the call's reason accepted.
func ReportSyntaxOverride(ctx context.Context, tc ToolContext, written ...string) {
	reason, paths := syntaxhealth.Overridden(ctx, written...)
	if len(paths) == 0 || tc.Effects.Out == nil {
		return
	}
	tc.Effects.Out.Facts = tc.Effects.Out.Facts.WithFeedback(policycode.SyntaxCheckOverridden, map[string]any{
		"path": paths[0], "paths": paths, SyntaxOverrideField: reason,
	}, &api.FeedbackSubject{Kind: "path", ID: paths[0]})
}
