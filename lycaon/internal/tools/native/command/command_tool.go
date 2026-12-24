package command

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	terminaltool "github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// DeclaredVerifyCommand resolves the project's verification command.
type DeclaredVerifyCommand func(projectDir string) (string, error)

// CommandTool executes commands within the invocation's confinement boundary.
type CommandTool struct {
	DeclaredCommand DeclaredVerifyCommand
	Runner          *hostcmd.Runner
	Boundary        *sandbox.Boundary
	Background      *bgprocess.Registry
	FailureTracker  *CommandFailureTracker
	// Programs is the v1 program entry every non-capture call runs through.
	Programs *ProgramRuntime
}

// CaptureInvocation reports the retained one-shot capture interactions,
// terminal_capture and snapshot_capture, which keep their reviewed confined
// runner. Every other command call is a v1 program.
func CaptureInvocation(args map[string]any) bool {
	_, terminal := args["terminal_capture"]
	_, snapshot := args["snapshot_capture"]
	return terminal || snapshot
}

// Run executes a v1 program through the program entry, or one retained capture.
func (t *CommandTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	if tctx.Source.AskMode {
		if reject := tools.AskModeCommandFieldReject("command", args); reject != nil {
			return "", reject
		}
		tctx.Source.ReadOnly = true
	}
	if _, _, err := objective.ValidateCommandArgs(args); err != nil {
		return "", err
	}
	tctx.Execution.VerificationCheck = VerificationRequested(args)
	if t.DeclaredCommand != nil {
		declared, err := t.DeclaredCommand(tctx.ActiveRootPath())
		if err != nil {
			slog.WarnContext(ctx, "project check command unavailable", "error", err)
		}
		tctx.Execution.VerificationCheck = tctx.Execution.VerificationCheck || (strings.TrimSpace(declared) != "" && commandsurface.SameCommandLine(CanonicalCommandKey(tctx, args), declared))
	}
	if t.Runner == nil {
		return "", fmt.Errorf("command runner not configured")
	}
	if t.FailureTracker == nil {
		t.FailureTracker = NewCommandFailureTracker()
	}
	if !CaptureInvocation(args) {
		if t.Programs == nil {
			return "", fmt.Errorf("command program runtime is not configured")
		}
		if t.Programs.FailureTracker == nil {
			t.Programs.FailureTracker = t.FailureTracker
		}
		return t.Programs.Run(ctx, "command", args, tctx)
	}
	res, outcome, err := t.confined().Run(ctx, args, tctx)
	if err != nil {
		return "", err
	}
	if !outcome.Finished {
		result, err := EncodeCommandRunning(tctx, outcome, WaitBudget(args))
		return result, err
	}
	StampBoundaryRefusal(tctx, res)
	if out := tctx.Effects.Out; out != nil && (outcome.Terminal == nil || !outcome.Terminal.TimedOut) {
		t.Programs.reviewPathRefusals(ctx, tctx, "command", CanonicalCommandKey(tctx, args), out.Facts.Confine)
	}
	StampIndexWatch(tctx, outcome.IndexWatch)
	commandVerdict, _ := VerdictFor(res)
	StampSourceRun(tctx, res, commandVerdict, outcome)
	var payload any = res
	if outcome.Terminal != nil {
		caption := terminalCaptureCaption(args)
		capture := terminaltool.CaptureFromScreen(ctx, t.Background, tctx, outcome.Terminal.Screen, caption, outcome.Terminal.TimedOut)
		payload = struct {
			*hostcmd.Result
			TerminalCapture         terminaltool.SnapshotResult `json:"terminal_capture"`
			ProgramRunningAtCapture bool                        `json:"program_running_at_capture"`
		}{Result: res, TerminalCapture: capture, ProgramRunningAtCapture: outcome.Terminal.TimedOut}
	} else if outcome.SnapshotCapture != nil {
		payload = struct {
			*hostcmd.Result
			SnapshotCapture *SnapshotCaptureResult `json:"snapshot_capture"`
		}{Result: res, SnapshotCapture: outcome.SnapshotCapture}
	}
	out, err := literaljson.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("command encode: %w", err)
	}
	return string(out), nil
}

// confined binds this tool's wiring to the shared confined-foreground path.
func (t *CommandTool) confined() ConfinedForeground {
	return ConfinedForeground{
		Background:     t.Background,
		FailureTracker: t.FailureTracker,
		Runner:         t.Runner,
		Boundary:       t.Boundary,
		ToolName:       "command",
	}
}

// CommandConfinementReport builds the process boundary report.
func CommandConfinementReport(
	boundary confine.Boundary, posture string, local confine.LocalNetworkGrant,
	packageExecution *packageexec.Execution,
) confine.Report {
	report := confine.ReportOf(boundary)
	report.NetworkPosture = posture
	report = report.WithLocalNetwork(local)
	if packageExecution != nil {
		report = report.WithRemotePackageExecution(packageExecution.AllowedHosts, packageExecution.ApprovedReadPaths)
	}
	return report
}

// CommandResultFromOutcome builds a finished foreground result.
func CommandResultFromOutcome(
	outcome RunOutcome,
	local confine.LocalNetworkGrant,
	packageExecution *packageexec.Execution,
) *hostcmd.Result {
	res := &hostcmd.Result{
		Stages:            outcome.Snapshot.Stages,
		ExitCode:          outcome.Snapshot.ExitCode,
		Tail:              outcome.Snapshot.Tail,
		OK:                outcome.Snapshot.ExitCode == 0 && outcome.Snapshot.Failure == nil && !outcome.Snapshot.TerminationReason.IsStopped() && (outcome.Snapshot.TerminationReason != bgprocess.TerminationTimedOut || outcome.Terminal != nil),
		ExecFailure:       outcome.Snapshot.Failure,
		TerminationReason: string(outcome.Snapshot.TerminationReason),
		Network:           outcome.Network,
		Report:            CommandConfinementReport(outcome.Boundary, outcome.NetworkPosture, local, packageExecution).WithSandboxRefusals(outcome.Refusals),
		StdinProvided:     outcome.IO.StdinProvided,
		StdinFrom:         outcome.IO.StdinFrom,
		StdoutTo:          outcome.IO.StdoutTo,
		StderrTo:          outcome.IO.StderrTo,
		EnvKeys:           outcome.IO.EnvKeys,
		Cwd:               outcome.Cwd,
		LeftRunning:       outcome.LeftRunning,
		SettledProcesses:  outcome.SettledProcesses,
		SourceWindow:      outcome.SourceWindow,
		LaunchDrafts:      outcome.Drafts,
	}
	res.Tail = enginepaths.RewriteWorkerBranchPaths(res.Tail) // compilers print the absolute cwd
	if snap := outcome.Snapshot; len(snap.Output) > len(snap.Tail) || snap.OutputEvicted {
		res.Truncated = true
		res.OriginalTailBytes = len(snap.Output)
		res.WireSpillPath = outcome.SpillPath
	}
	if tail, truncated, orig := capOpaqueTail(res.Tail, 0); truncated {
		res.Tail = tail
		res.Truncated = true
		res.OriginalTailBytes = max(res.OriginalTailBytes, orig)
	}
	return res
}

func capOpaqueTail(tail string, maxBytes int) (capped string, truncated bool, originalBytes int) {
	originalBytes = len(tail)
	cap := tooloutput.EffectiveMaxSpillFileBytes(maxBytes)
	if originalBytes <= cap {
		return tail, false, originalBytes
	}
	return tooloutput.CapSpillBytes(tail, maxBytes), true, originalBytes
}

// rewriteTailDisplayPaths renders absolute paths under any attached root in a
// command tail with their canonical session spelling.
func rewriteTailDisplayPaths(tctx tools.ToolContext, tail string) string {
	return projectroot.RewriteAttachedRootPaths(tctx.Source.Roots, tctx.Source.ActiveRootID, tail)
}

// captureProcessHandle records a live process on the invocation.
func captureProcessHandle(tctx tools.ToolContext, handle string, running bool) {
	if tctx.Effects.Out == nil || strings.TrimSpace(handle) == "" {
		return
	}
	tctx.Effects.Out.Process = &api.ToolProcessHandle{Handle: handle, Running: running}
}

// EncodeCommandRunning renders a foreground command promoted to a live handle,
// with what the kernel has refused it so far.
func EncodeCommandRunning(tctx tools.ToolContext, outcome RunOutcome, budget time.Duration) (string, error) {
	captureProcessHandle(tctx, outcome.Handle, true)
	report := CommandConfinementReport(
		outcome.Boundary, outcome.NetworkPosture, tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution,
	)
	if outcome.Boundary.Applied {
		stamped := confine.StampRefusal("command", tctx.Identity.SessionID, outcome.Boundary, confine.RefusalContext{
			MediatedNetwork:        outcome.Network,
			RemotePackageExecution: report.RemotePackageExecution,
			Running:                true,
			Refusals:               outcome.Refusals,
		})
		report.BoundaryRefusal = string(stamped.Attribution)
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Facts = tools.ApplyRefusalFacts(tctx.Effects.Out.Facts, stamped)
		}
	}
	out, err := literaljson.Marshal(hostcmd.CommandRunningResult{
		Running:      true,
		Handle:       outcome.Handle,
		Stages:       outcome.Snapshot.Stages,
		Tail:         rewriteTailDisplayPaths(tctx, outcome.Snapshot.Tail),
		WaitedMs:     int(budget.Milliseconds()),
		Network:      outcome.Network,
		Report:       report.WithSandboxRefusals(outcome.Refusals),
		SourceWindow: outcome.SourceWindow,
		LaunchDrafts: outcome.Drafts,
	})
	if err != nil {
		return "", fmt.Errorf("command running encode: %w", err)
	}
	return string(out), nil
}

// VerificationRequested reports whether verification check mode was passed in args.
func VerificationRequested(args map[string]any) bool {
	requested, _ := args["verification"].(bool)
	return requested
}

// VerdictFor maps execution termination to verification outcome.
func VerdictFor(res *hostcmd.Result) (string, string) {
	if res == nil {
		return api.SourceVerdictUnverifiable, "boundary_refused"
	}
	if res.BoundaryRefusal != "" {
		return api.SourceVerdictUnverifiable, "boundary_refused"
	}
	switch {
	case res.TerminationReason == string(bgprocess.TerminationTimedOut):
		return api.SourceVerdictUnverifiable, "host_deadline"
	case bgprocess.TerminationReason(res.TerminationReason).IsStopped():
		return api.SourceVerdictUnverifiable, "host_stopped"
	}
	if res.OK {
		return api.SourceVerdictPassed, ""
	}
	return api.SourceVerdictFailed, ""
}

// StampSourceRun attaches terminal evidence to the invocation receipt.
func StampSourceRun(tctx tools.ToolContext, res *hostcmd.Result, verdict string, outcome RunOutcome) {
	if tctx.Effects.Out == nil || res == nil {
		return
	}
	tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
		CheckID: tctx.Identity.ToolCallID, IsCheck: outcome.IsCheck,
		Command:        hostcmd.CommandLine(res.Stages),
		ExitCode:       res.ExitCode,
		Verdict:        verdict,
		SourceRevision: outcome.SourceRevision, SourceRootDigest: outcome.SourceRootDigest, Cwd: outcome.Cwd,
		UserIntentID: tctx.Turn.UserIntentID, WorkflowRunID: tctx.Turn.WorkflowRunID,
	}
}
