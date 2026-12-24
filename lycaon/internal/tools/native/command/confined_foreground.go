package command

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// ConfinedForeground is the shared boundary for agent-chosen commands.
type ConfinedForeground struct {
	Background     *bgprocess.Registry
	FailureTracker *CommandFailureTracker
	Runner         *hostcmd.Runner
	Boundary       *sandbox.Boundary
	ToolName       string
}

// Run returns a finished result or a promoted live handle. The command's
// source observation window spans the process: it closes with a finished
// command and rides a promoted one to its exit.
func (c ConfinedForeground) Run(
	ctx context.Context,
	args map[string]any,
	tctx tools.ToolContext,
) (*hostcmd.Result, RunOutcome, error) {
	if reject := rejectDisallowedDesktopCapture(tctx, args); reject != nil {
		return nil, RunOutcome{}, reject
	}
	window := openCommandWindow(ctx, tctx, c.ToolName, CanonicalCommandKey(tctx, args))
	if window.unrecorded != nil && !tctx.Source.ReadOnly {
		return nil, RunOutcome{}, startNotRecordedReject(window.unrecorded)
	}
	outcome, err := c.dispatch(ctx, args, tctx)
	if err == nil {
		window.noteBoundary(outcome.Boundary)
	}
	switch {
	case err != nil || outcome.Finished:
		window.closeNow(ctx)
	default:
		window.closeOnExit(ctx, c.Background, tctx.Identity.SessionID, outcome.Handle)
	}
	outcome.SourceWindow = window.fact()
	stateObservation(tctx, outcome.SourceWindow)
	if err != nil || !outcome.Finished {
		return nil, outcome, err
	}
	res := CommandResultFromOutcome(outcome, tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution)
	res.Tail = rewriteTailDisplayPaths(tctx, res.Tail)

	if err := rejectCommandNotFound(res, args); err != nil && !CaptureInvocation(args) {
		outcome.IndexWatch.Release()
		return nil, outcome, nameCatalogAlternates(err, tctx.Host.ExecutableAlternates)
	}
	if err := rejectCommandExecDenied(res, args); err != nil {
		outcome.IndexWatch.Release()
		return nil, outcome, err
	}

	appendBoundaryNotes(c.ToolName, tctx.Identity.SessionID, outcome, res)
	return res, outcome, nil
}

// StampBoundaryRefusal records a confinement refusal on the invocation.
func StampBoundaryRefusal(tctx tools.ToolContext, res *hostcmd.Result) {
	if tctx.Effects.Out == nil || res == nil {
		return
	}
	tctx.Effects.Out.Facts = tools.ApplyRefusalFacts(tctx.Effects.Out.Facts, confine.StampedRefusal{
		Attribution:   confine.FailureAttribution(res.BoundaryRefusal),
		GuidanceCodes: res.GuidanceCodes,
		Observation:   res.Observation,
	})
}

func (c ConfinedForeground) dispatch(
	ctx context.Context,
	args map[string]any,
	tctx tools.ToolContext,
) (RunOutcome, error) {
	if _, ok := args["terminal_capture"]; ok {
		return runCommandTerminalCapture(
			ctx, c.Background, c.FailureTracker, c.Runner, c.Boundary,
			args, tctx, nil, c.ToolName,
		)
	}
	if _, ok := args["snapshot_capture"]; ok {
		return runCommandSnapshotCapture(
			ctx, c.Background, c.FailureTracker, c.Runner, c.Boundary,
			args, tctx, nil, c.ToolName,
		)
	}
	return runCommandForeground(
		ctx, c.Background, c.FailureTracker, c.Runner, c.Boundary, args, tctx,
		WaitBudget(args), true, nil, c.ToolName,
	)
}

// rejectDisallowedDesktopCapture refuses a parsed plan that runs a desktop
// capture program; an unparsable plan is left to the handler's own refusal.
func rejectDisallowedDesktopCapture(tctx tools.ToolContext, args map[string]any) error {
	plan, err := tctx.CommandPlan(args)
	if err == nil {
		for _, stage := range plan.Stages {
			if reject := desktopCaptureRefusal(stage.Name, CanonicalCommandKey(tctx, args)); reject != nil {
				return reject
			}
		}
	}
	return nil
}

// desktopCaptureRefusal refuses launching a desktop screen capture program by
// its executable identity; offscreen snapshots need no OS screen permission.
func desktopCaptureRefusal(program, line string) error {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(program)))
	if base != "screencapture" && base != "scrot" && base != "xwd" {
		return nil
	}
	return toolrejection.RejectInvalidArguments(policycode.DesktopCaptureDisallowed, map[string]any{
		"command": line,
		"reason":  "desktop_screen_capture_disallowed",
		"instead": "Use command with snapshot_capture or APP_SNAPSHOT to render views offscreen in-process without OS permissions",
	})
}
