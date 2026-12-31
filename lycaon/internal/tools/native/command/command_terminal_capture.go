package command

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func runCommandTerminalCapture(
	ctx context.Context,
	registry *bgprocess.Registry,
	tracker *CommandFailureTracker,
	runner *hostcmd.Runner,
	boundary *sandbox.Boundary,
	args map[string]any,
	tctx tools.ToolContext,
	extraWriteRoots []string,
	toolName string,
) (RunOutcome, error) {
	if contract, ok := toolcontract.Lookup(toolName); !ok || !contract.Supports(toolcontract.CapabilityTerminalCapture) {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "terminal_capture_is_command_only"})
	}
	if field := tools.CommandCaptureConflict(args, tools.CommandTerminalCapture); field != "" {
		return RunOutcome{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "terminal_capture_incompatible", "field": field})
	}
	plan, err := tctx.CommandPlan(args)
	if err != nil {
		return RunOutcome{}, err
	}
	stages := plan.Stages
	if len(stages) != 1 {
		// A sealed screen captures one process, not a sequence.
		return RunOutcome{}, commandsurface.ErrSequenceUnsupported
	}
	if !stages[0].Streams.Terminal() {
		// The terminal owns stdin, stdout, and stderr; a file redirection has nowhere to attach.
		return RunOutcome{}, &argv.RedirectionError{Issue: argv.IssueSurfaceUnsupported, Operator: argv.RenderRedirects(stages[0].Redirects)}
	}
	ioParams, err := CommandIO(ctx, boundary, tctx, plan, args, toolName)
	if err != nil {
		return RunOutcome{}, err
	}
	cwdArg, _ := args["cwd"].(string)
	cwd, cwdDisplay, err := projectpaths.CommandCwd(ctx, tctx, cwdArg)
	if err != nil {
		return RunOutcome{}, err
	}
	if err := tools.ValidateWorkerBranch(ctx, tctx); err != nil {
		return RunOutcome{}, err
	}
	if reject := rejectPwdEnvMismatch(tctx, args, CanonicalCommandKey(tctx, args), cwd, cwdDisplay); reject != nil {
		return RunOutcome{}, reject
	}
	commandLine := CanonicalCommandKey(tctx, args)
	approach := commandFailureApproachKey(CanonicalToolArgs(tctx, args))
	observeSource := commandSourceReader(ctx, tctx, commandFailureSourceRoot(tctx, cwd))
	failureAttempt, reject := tracker.begin(tctx.Identity.SessionID, approach, commandLine, observeSource)
	if reject != nil {
		return RunOutcome{}, reject
	}
	if err := runner.ValidateStages(ctx, stages); err != nil {
		return RunOutcome{}, err
	}
	bound, err := bindCommandForegroundConfine(ctx, tctx, extraWriteRoots, nil, commandLine, toolName, true)
	if err != nil {
		return RunOutcome{}, err
	}
	if registry == nil {
		bound.close(ctx)
		return RunOutcome{}, fmt.Errorf("background registry not configured")
	}
	directIPApplied := bound.directIPApplied
	if directIPApplied {
		tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleStarted)
	}
	request := hostcmd.Request{
		Launch:     agentCommandLaunch(tctx, toolName, bound.confinement, bound.lease, commandLine),
		ProjectDir: cwd, RootID: tctx.FolderID(cwd), ProfileID: tctx.ProfileID(), Stages: stages, IOParams: ioParams,
		PathExtra:  append([]string(nil), tctx.Host.HostResourcePathExtra...),
		ServiceEnv: append([]string(nil), tctx.Host.HostResourceEnv...),
	}
	facts := confine.SpawnFacts{
		Report: confine.ReportOf(confine.BoundaryOf(bound.confinement)).
			WithLocalNetwork(tools.LocalNetworkGrantOf(tctx)),
		Action: bound.lease,
	}
	if tctx.Files.PackageExecution != nil {
		facts.Report = facts.Report.WithRemotePackageExecution(tctx.Files.PackageExecution.AllowedHosts, tctx.Files.PackageExecution.ApprovedReadPaths)
	}
	if bound.lease != nil {
		facts.Network = bound.lease.ObservedHosts
	}
	if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
		// Nothing ran: release the action's boundary before refusing.
		bound.close(ctx)
		if directIPApplied {
			tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleCompleted)
		}
		return RunOutcome{}, toolrejection.HeldHandOffReject(toolName, err)
	}
	request.Launch.PrepareStage = tctx.ProcessStageDelivery(args, stages, toolName)
	var drafts toolcontract.LaunchDrafts
	var source commandSourceIdentity
	var verifyStart tools.VerificationStartSnapshot
	request.BeforeStart = func(ctx context.Context) (hostcmd.SourceIdentity, error) {
		var err error
		drafts, err = tools.SaveLaunchDrafts(ctx, tctx)
		if err != nil {
			return hostcmd.SourceIdentity{}, err
		}
		source = captureVerificationSource(ctx, tctx)
		verifyStart = captureVerificationStart(ctx, tctx)
		return hostcmd.SourceIdentity{
			Revision:          source.Revision,
			RootDigest:        source.Root,
			VerificationStart: hostcmdVerificationStart(verifyStart),
		}, nil
	}
	captured, runErr := registry.Terminal.RunPTYCapture(
		ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID, tctx.Identity.ProjectID, request, runner,
		terminalCaptureWinSize(args), facts,
	)
	if directIPApplied {
		tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleCompleted)
	}
	var network []confine.EgressHost
	if bound.lease != nil {
		network = bound.close(ctx)
		tools.RecordMediatedEgress(ctx, tctx, toolName, network)
	}
	refusals := bound.lease.SettledRefusals(ctx)
	if reject := projectpaths.StartFolderReject(ctx, runErr, cwdDisplay); reject != nil {
		return RunOutcome{}, reject
	}
	if runErr != nil {
		if denied := rejectStartCommandExecDenied(runErr); denied != nil {
			return RunOutcome{}, denied
		}
		if !errors.Is(runErr, exec.ErrNotFound) && !confine.IsCommandNotFound(runErr) {
			return RunOutcome{}, runErr
		}
		line := fmt.Sprintf("bash: %s: command not found", stages[0].Name)
		captured = bgprocess.PTYCaptureResult{
			Screen:   bgprocess.ScreenSnapshot{Cols: max(80, len(line)), Rows: 1, Lines: []string{line}},
			ExitCode: 127,
		}
	}
	tools.CaptureExternalAccess(tctx, network, directIPApplied)
	tail := terminalScreenText(captured.Screen)
	tracker.record(failureAttempt, captured.ExitCode == 0 || captured.TimedOut)
	return RunOutcome{
		IsCheck:        tctx.Execution.VerificationCheck,
		SourceRevision: source.Revision, SourceRootDigest: source.Root,
		VerificationStart: verifyStart,
		Finished:          true,
		Snapshot:          TerminalCaptureSnapshot(captured, stages[0].EchoLine(), tail),
		Boundary:          captured.Boundary, Network: network, Refusals: refusals, IO: ioParams, Cwd: cwdDisplay,
		Terminal: &captured, Drafts: drafts,
	}, nil
}

func terminalCaptureWinSize(args map[string]any) lycexec.WinSize {
	config, _ := args["terminal_capture"].(map[string]any)
	winsize, _ := config["winsize"].(map[string]any)
	cols, _ := winsize["cols"].(float64)
	rows, _ := winsize["rows"].(float64)
	return lycexec.WinSize{Cols: uint16(cols), Rows: uint16(rows)}
}

func terminalCaptureCaption(args map[string]any) string {
	config, _ := args["terminal_capture"].(map[string]any)
	caption, _ := config["caption"].(string)
	return strings.TrimSpace(caption)
}

func terminalScreenText(screen bgprocess.ScreenSnapshot) string {
	lines := make([]string, 0, len(screen.Lines))
	for _, line := range screen.Lines {
		lines = append(lines, strings.TrimRight(line, " "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func TerminalCaptureSnapshot(captured bgprocess.PTYCaptureResult, command, tail string) bgprocess.Snapshot {
	reason := bgprocess.TerminationExited
	status := captured.ExitCode
	hasExit := true
	stageExit := &status
	if captured.TimedOut {
		reason = bgprocess.TerminationTimedOut
		status, hasExit, stageExit = 0, false, nil
	}
	return bgprocess.Snapshot{
		HasExit: hasExit, ExitCode: status, Tail: tail, TerminationReason: reason,
		Stages: []hostcmd.StageResult{{Command: command, ExitCode: stageExit, Failed: hasExit && status != 0}},
	}
}
