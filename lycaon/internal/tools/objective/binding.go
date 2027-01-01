package objective

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResolvedObjective is a host-validated progress verification objective bound
// to the current session and user intent.
type ResolvedObjective struct {
	CheckID       uint64
	Objective     progress.VerificationObjective
	DeclaredAt    time.Time
	RootSessionID string
}

// BindAdmission records that a call checks a resolved objective by running the
// checked command text.
func BindAdmission(ctx context.Context, resolved ResolvedObjective, tc tools.ToolContext, tool, checked string) *invocation.ProgramObjectiveBinding {
	return &invocation.ProgramObjectiveBinding{
		SessionID:      tc.Identity.SessionID,
		RootSessionID:  resolved.RootSessionID,
		ToolCallID:     tc.Identity.ToolCallID,
		ToolName:       tool,
		RunDisposition: ClassifyRunDisposition(resolved.Objective, checked),
		DisplayName:    ScreenDisplayText(ctx, checked),
		CheckID:        resolved.CheckID,
		Objective:      resolved.Objective,
		DeclaredAt:     resolved.DeclaredAt,
		AdmittedAt:     time.Now().UTC(),
	}
}

// Resolve resolves a declared progress verification objective for the current
// session and user intent.
func Resolve(
	ctx context.Context,
	store progress.Store,
	tc tools.ToolContext,
	tool string,
	id string,
) (ResolvedObjective, error) {
	if !progress.IsValidRowID(id) {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "command",
			"reason": "verify names a progress row as p<N>",
		})
	}
	if store == nil || tc.Identity.SessionID == "" || tc.Identity.ToolCallID == "" {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "command",
			"reason": "verification requires a scoped tool invocation",
		})
	}
	root := tc.ChatSessionID()
	if root == "" || root != tc.Identity.SessionID {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "command",
			"reason": "verification objective belongs to another session",
		})
	}
	snap, err := store.Snapshot(ctx, root)
	if err != nil {
		return ResolvedObjective{}, err
	}
	var check progress.VerificationRecord
	for _, r := range snap.Rows {
		if r.ID == id && r.Verification != nil {
			check = *r.Verification
			break
		}
	}
	objective := check.Objective
	if objective.ItemID == "" || objective.TurnID != tc.Turn.UserIntentID || objective.SessionID != root {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "command",
			"reason": "verification objective is unavailable in this turn",
		})
	}
	if err := objective.Validate(); err != nil {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "command",
			"reason": err.Error(),
		})
	}
	return ResolvedObjective{
		CheckID:       check.CheckID,
		Objective:     objective,
		DeclaredAt:    check.DeclaredAt,
		RootSessionID: root,
	}, nil
}

// ClassifyRunDisposition reports a run as "exact" only when the checked command
// text is the declared checker of a source_tree objective. Any variant, subset
// or wrapper is "related" and can never certify the objective.
func ClassifyRunDisposition(o progress.VerificationObjective, checked string) api.VerificationRunDisposition {
	if o.Artifact.Kind == progress.VerificationArtifactSourceTree && o.Predicate.Checker != "" && checked == o.Predicate.Checker {
		return api.VerificationRunDispositionExact
	}
	return api.VerificationRunDispositionRelated
}

// GoJSONChecker recognizes a literal Go test -json invocation. A saved or piped
// stream cannot attest that a test runner executed against this version.
func GoJSONChecker(source string) bool {
	env, cmd, args, err := argv.SplitCommandLine(source)
	if err != nil || len(env) != 0 {
		return false
	}
	if cmd == "external" && len(args) > 1 && args[0] == "--" {
		cmd, args = args[1], args[2:]
	}
	if filepath.Base(cmd) != "go" || len(args) < 2 || args[0] != "test" {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "-exec" || strings.HasPrefix(arg, "-exec=") || arg == "-args" {
			return false
		}
	}
	return slices.Contains(args[1:], "-json")
}
