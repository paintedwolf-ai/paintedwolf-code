package writescope

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// Orchestrating reports a lead's turn on a surface that leaves writing to
// workers.
func Orchestrating(profileID, turnSurfaceID string) bool {
	return profileID == toolcontract.CoordinatorProfileID && surfacecatalog.ExecutionMode(turnSurfaceID) == surfacecatalog.ExecutionModeOrchestrate
}

// Reject states a scope failure of a tool call. A lead that is not
// orchestrating keeps the raw error, which the tool's observation reads.
func Reject(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, profileID, tool string, err error) error {
	if errors.Is(err, sandbox.ErrPathEscape) {
		return &toolrejection.ToolReject{Code: policycode.SurveyPathEscape, Data: map[string]any{"path": path, "reason": err.Error()}}
	}
	if profileID == toolcontract.CoordinatorProfileID && !Orchestrating(profileID, tctx.Turn.TurnSurfaceID) {
		return err
	}
	return RejectInProgram(ctx, boundary, tctx, path, profileID, tool, "", err)
}

// RejectInProgram states a scope failure that settles inside a command, where
// no tool executor reads the raw error. kind names a redirect.
func RejectInProgram(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, profileID, tool, kind string, err error) error {
	var scopeErr *sandbox.ScopeError
	if !errors.As(err, &scopeErr) || scopeErr.Kind != sandbox.ScopeWrite {
		return err
	}
	if path == "" {
		path = scopeErr.Path
	}
	reject := &toolrejection.ToolReject{Code: policycode.WriteScopeDenied}
	if Orchestrating(profileID, tctx.Turn.TurnSurfaceID) {
		reject.Code, reject.Data = policycode.CoordinatorOrchestrateWriteDenied, tctx.Turn.OrchestrationFacts(profileID, tool)
		if path != "" {
			reject.Data["path"] = path
		}
	} else {
		globs := deniedBy(ctx, boundary, scopeErr, profileID)
		if profileID == "" {
			profileID = toolprofiles.DefaultToolProfileID
		}
		reject.Data = map[string]any{
			"path": path, "tool": tool, "profile": profileID,
			"patterns_list": markdownList(globs), "patterns_count": len(globs),
		}
	}
	if kind != "" {
		reject.Data["kind"] = kind
	}
	return reject
}

// deniedBy lists the patterns of the scope that refused.
func deniedBy(ctx context.Context, boundary *sandbox.Boundary, scopeErr *sandbox.ScopeError, profileID string) []string {
	switch {
	case boundary == nil:
		return nil
	case scopeErr.Profile == toolcontract.CoordinatorProductWriteScope:
		return boundary.NamedWriteGlobs(scopeErr.Profile)
	}
	return boundary.WriteGlobsForProfile(ctx, profileID)
}

func markdownList(globs []string) string {
	var b strings.Builder
	for _, g := range globs {
		if g = strings.TrimSpace(g); g != "" {
			fmt.Fprintf(&b, "- `%s`\n", g)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
