package objective

import (
	"bufio"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResolvedObjective is a host-validated progress verification objective bound
// to the current session and user intent.
type ResolvedObjective struct {
	Objective     progress.VerificationObjective
	DeclaredAt    time.Time
	RootSessionID string
}

// BindAdmission validates and resolves an optional objective_id on command/verify
// admission, returning nil when no objective_id was supplied.
func BindAdmission(
	ctx context.Context,
	store progress.Store,
	rootSession func(context.Context, string) string,
	tc tools.ToolContext,
	tool, source string,
	args map[string]any,
) (*invocation.ProgramObjectiveBinding, error) {
	objID, ok := args["objective_id"].(string)
	if !ok || strings.TrimSpace(objID) == "" {
		return nil, nil
	}
	if tool == "command" {
		if _, _, err := ValidateCommandArgs(args); err != nil {
			return nil, err
		}
	}
	resolved, err := Resolve(ctx, store, rootSession, tc, tool, objID)
	if err != nil {
		return nil, err
	}
	return &invocation.ProgramObjectiveBinding{
		SessionID:      tc.Identity.SessionID,
		RootSessionID:  resolved.RootSessionID,
		ToolCallID:     tc.Identity.ToolCallID,
		ToolName:       tool,
		RunDisposition: ClassifyRunDisposition(resolved.Objective, source),
		DisplayName:    ScreenDisplayText(ctx, source),
		Objective:      resolved.Objective,
		DeclaredAt:     resolved.DeclaredAt,
		AdmittedAt:     time.Now().UTC(),
	}, nil
}

// ValidateCommandArgs validates objective_id on command calls before launch.
// Returns (objectiveID, hasObjective, rejectErr).
func ValidateCommandArgs(args map[string]any) (string, bool, error) {
	raw, present := args["objective_id"]
	if !present || raw == nil {
		return "", false, nil
	}
	id, ok := raw.(string)
	if !ok || !progress.IsValidRowID(id) {
		return "", false, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   "command",
			"field":  "objective_id",
			"reason": "objective_id must match p<N>",
		})
	}
	verificationRequested, _ := args["verification"].(bool)
	if !verificationRequested {
		return "", false, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   "command",
			"field":  "verification",
			"reason": "objective_id on command requires verification: true",
		})
	}
	_, terminal := args["terminal_capture"]
	_, snapshot := args["snapshot_capture"]
	if terminal || snapshot {
		return "", false, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   "command",
			"field":  "objective_id",
			"reason": "objective_id cannot be combined with terminal_capture or snapshot_capture",
		})
	}
	return id, true, nil
}

// Resolve resolves a declared progress verification objective for the current
// session and user intent. Shared by verify and command.
func Resolve(
	ctx context.Context,
	store progress.Store,
	rootSession func(context.Context, string) string,
	tc tools.ToolContext,
	tool string,
	id string,
) (ResolvedObjective, error) {
	if !progress.IsValidRowID(id) {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "objective_id",
			"reason": "objective_id must match p<N>",
		})
	}
	if store == nil || rootSession == nil || tc.Identity.SessionID == "" || tc.Identity.ToolCallID == "" {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "objective_id",
			"reason": "verification requires a scoped tool invocation",
		})
	}
	root := rootSession(ctx, tc.Identity.SessionID)
	if root == "" || root != tc.Identity.SessionID {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "objective_id",
			"reason": "verification objective belongs to another session",
		})
	}
	snap, err := store.Snapshot(ctx, root)
	if err != nil {
		return ResolvedObjective{}, err
	}
	var objective progress.VerificationObjective
	var declared time.Time
	for _, r := range snap.Rows {
		if r.ID == id && r.Verification != nil {
			objective = r.Verification.Objective
			declared = r.Verification.DeclaredAt
			break
		}
	}
	if objective.ItemID == "" || objective.TurnID != tc.Turn.UserIntentID || objective.SessionID != root {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "objective_id",
			"reason": "verification objective is unavailable in this turn",
		})
	}
	if err := objective.Validate(); err != nil {
		return ResolvedObjective{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
			"tool":   tool,
			"field":  "objective_id",
			"reason": err.Error(),
		})
	}
	return ResolvedObjective{
		Objective:     objective,
		DeclaredAt:    declared,
		RootSessionID: root,
	}, nil
}

// ClassifyRunDisposition classifies an admitted command/verify invocation as
// "exact" only when its source matches the declared checker for a source_tree
// objective. Any variant, subset, or wrapper is "related" and can never certify
// the objective.
func ClassifyRunDisposition(o progress.VerificationObjective, source string) api.VerificationRunDisposition {
	if o.Artifact.Kind == progress.VerificationArtifactSourceTree && o.Predicate.Checker != "" && textfile.StringSHA256(source) == o.Predicate.Checker {
		return api.VerificationRunDispositionExact
	}
	return api.VerificationRunDispositionRelated
}

// GoSuiteObservation parses go test -json output for the declared package or
// package::test selector. A final package pass alone also describes a package
// with no tests; count only actual run/terminal pairs. Malformed or clipped
// streams cannot pass.
func GoSuiteObservation(output, selector string) (int, string, bool) {
	pkg, test, _ := strings.Cut(selector, "::")
	running := map[string]bool{}
	finished := map[string]bool{}
	skipped := 0
	verdict := ""
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		var event struct{ Action, Package, Test string }
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			return 0, "", false
		}
		if event.Package != pkg {
			continue
		}
		if event.Test == "" {
			if event.Action == "fail" {
				verdict = "fail"
			} else if event.Action == "pass" && verdict != "fail" {
				verdict = "pass"
			}
			continue
		}
		if test != "" && event.Test != test {
			continue
		}
		switch event.Action {
		case "run":
			running[event.Test] = true
		case "pass", "fail", "skip":
			if !running[event.Test] {
				return 0, "", false
			}
			delete(running, event.Test)
			if event.Action == "skip" {
				skipped++
			} else if prev, seen := finished[event.Test]; !seen || prev {
				finished[event.Test] = event.Action == "pass"
			}
		}
	}
	if scanner.Err() != nil || verdict == "" || len(running) != 0 {
		return 0, "", false
	}
	if test != "" && len(finished) > 0 {
		verdict = "pass"
		if !finished[test] {
			verdict = "fail"
		}
	}
	for _, passed := range finished {
		if !passed {
			verdict = "fail"
		}
	}
	return len(finished), verdict, len(finished) == 0 && skipped > 0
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
