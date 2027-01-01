package command

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// commandCancelCleanupTimeout outlasts the kill fallback so a cancelled command
// settles inline instead of being promoted as still running.
const commandCancelCleanupTimeout = exec.TerminateGrace + exec.PipelineWaitDelay + 3*time.Second

// RunOutcome carries an inline completion or a promoted process handle.
type RunOutcome struct {
	IsCheck           bool
	SourceRevision    string
	SourceRootDigest  string
	VerificationStart tools.VerificationStartSnapshot
	Finished          bool
	Handle            string
	Snapshot          bgprocess.Snapshot
	// Boundary records the confinement applied to this dispatch.
	Boundary       confine.Boundary
	NetworkPosture string
	Network        []confine.EgressHost
	// LeftRunning counts descendants that outlived this command.
	LeftRunning int
	// SettledProcesses counts live processes the host ended when the launch
	// settled after the command's own process exited.
	SettledProcesses osprocess.Ended
	IO               hostcmd.IOParams
	Terminal         *bgprocess.PTYCaptureResult
	// Cwd is the repo-relative process Dir ("." = root).
	Cwd string
	// SpillPath names the complete screened output when retention succeeded.
	SpillPath string
	// Refusals is what the kernel refused the action: settled when it
	// finished, and what a running result shows otherwise.
	Refusals confine.SandboxRefusals
	// IndexWatch is the Git index captured at spawn; the result's facts own it.
	IndexWatch      indexwatch.Snapshot
	SnapshotCapture *SnapshotCaptureResult
	// SourceWindow is the window ConfinedForeground observed this dispatch with.
	SourceWindow *hostcmd.SourceWindow
	// Drafts names the person's drafts the launch could not save.
	Drafts toolcontract.LaunchDrafts
}

// CanonicalToolArgs returns reference-bearing arguments when available.
func CanonicalToolArgs(tctx tools.ToolContext, args map[string]any) map[string]any {
	if tctx.Effects.CanonicalArgs != nil {
		return tctx.Effects.CanonicalArgs
	}
	return args
}

// CanonicalCommandKey returns the reference-bearing command identity.
func CanonicalCommandKey(tctx tools.ToolContext, args map[string]any) string {
	return commandsurface.PrimaryCommandLine(CanonicalToolArgs(tctx, args), nil)
}

// commandEgressIdentity supplies the shared subject for posture, leases, and attribution.
func commandEgressIdentity(tctx tools.ToolContext, toolName, commandLine string) confine.EgressCommand {
	return tools.CommandEgressIdentity(tctx, toolName, commandLine)
}

// commandNetworkPosture is the ask-line in force for this dispatch.
func commandNetworkPosture(tctx tools.ToolContext, toolName, commandLine string) string {
	return confine.PostureString(confine.EffectivePosture(commandEgressIdentity(tctx, toolName, commandLine)))
}

// WaitBudget resolves the inline wait budget from wait_ms (clamped to MaxCommandWait),
// falling back to DefaultCommandWait.
func WaitBudget(args map[string]any) time.Duration {
	budget := exec.DefaultCommandWait
	if v, ok := args["wait_ms"].(float64); ok && v > 0 {
		d := time.Duration(v) * time.Millisecond
		if d > exec.MaxCommandWait {
			budget = exec.MaxCommandWait
		} else {
			budget = d
		}
	}
	return budget
}

func commandRunID(tctx tools.ToolContext) string {
	if tctx.Identity.ParentSessionID != "" {
		return tctx.Identity.ParentSessionID
	}
	return tctx.Identity.SessionID
}

func allowConcurrent(args map[string]any) bool {
	v, _ := args["allow_concurrent"].(bool)
	return v
}

// runCommandForeground promotes jobs that exceed the foreground wait budget.
func runCommandForeground(
	ctx context.Context,
	registry *bgprocess.Registry,
	ft *CommandFailureTracker,
	runner *hostcmd.Runner,
	boundary *sandbox.Boundary,
	args map[string]any,
	tctx tools.ToolContext,
	budget time.Duration,
	confineJob bool,
	extraWriteRoots []string,
	toolName string,
) (RunOutcome, error) {
	if runner == nil {
		return RunOutcome{}, fmt.Errorf("command runner not configured")
	}
	plan, err := tctx.CommandPlan(args)
	if err != nil {
		return RunOutcome{}, err
	}
	stages := plan.Stages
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
	if tr := rejectPwdEnvMismatch(tctx, args, CanonicalCommandKey(tctx, args), cwd, cwdDisplay); tr != nil {
		return RunOutcome{}, tr
	}
	cmdKey := CanonicalCommandKey(tctx, args)
	approach := commandFailureApproachKey(CanonicalToolArgs(tctx, args))
	observeSource := commandSourceReader(ctx, tctx, commandFailureSourceRoot(tctx, cwd))
	failureAttempt, tr := ft.begin(tctx.Identity.SessionID, approach, cmdKey, observeSource)
	if tr != nil {
		return RunOutcome{}, tr
	}
	// Validate stages before acquiring confinement resources.
	profile := tctx.ProfileID()
	if err := runner.ValidateStages(ctx, stages); err != nil {
		return RunOutcome{}, err
	}
	bound, err := bindCommandForegroundConfine(ctx, tctx, extraWriteRoots, nil, cmdKey, toolName, confineJob)
	if err != nil {
		return RunOutcome{}, err
	}
	confinement := bound.confinement
	directIPApplied := bound.directIPApplied
	if registry == nil {
		bound.close(ctx)
		return RunOutcome{}, fmt.Errorf("background registry not configured")
	}
	req := hostcmd.Request{
		Launch:     agentCommandLaunch(tctx, toolName, confinement, bound.lease, cmdKey),
		ProjectDir: cwd,
		RootID:     tctx.FolderID(cwd),
		ProfileID:  profile,
		Stages:     stages,
		IOParams:   ioParams,
		PathExtra:  append([]string(nil), tctx.Host.HostResourcePathExtra...),
		ServiceEnv: append([]string(nil), tctx.Host.HostResourceEnv...),
	}
	spawnFacts := confine.SpawnFacts{Report: CommandConfinementReport(
		confine.BoundaryOf(confinement), commandNetworkPosture(tctx, toolName, cmdKey),
		tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution,
	), Action: bound.lease}
	if bound.lease != nil {
		spawnFacts.Network = bound.lease.ObservedHosts
	}
	if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
		bound.close(ctx)
		return RunOutcome{}, toolrejection.HeldHandOffReject(toolName, err)
	}
	req.Launch.PrepareStage = tctx.ProcessStageDelivery(args, stages, toolName)
	var drafts toolcontract.LaunchDrafts
	var source commandSourceIdentity
	var verifyStart tools.VerificationStartSnapshot
	req.BeforeStart = func(ctx context.Context) (hostcmd.SourceIdentity, error) {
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
	index := watchIndex(tctx, confinement)
	releaseHistory := tctx.Effects.Secrets.HoldLaunchSettlement(ctx)
	handle, err := registry.StartPipeline(ctx, bgprocess.PipelineSpec{
		IsCheck: tctx.Execution.VerificationCheck, Cwd: cwdDisplay,
		SessionID: tctx.Identity.SessionID, RootSessionID: tctx.ChatSessionID(),
		ProjectID: tctx.Identity.ProjectID, Request: req,
		Runner: runner,
		Mode:   bgprocess.JobModeAwaited, OriginTool: toolName,
		ToolCallID: tctx.Identity.ToolCallID, RunID: commandRunID(tctx),
		UserIntentID: tctx.Turn.UserIntentID, WorkflowRunID: tctx.Turn.WorkflowRunID,
		AllowConcurrent: allowConcurrent(args),
		Facts:           spawnFacts,
	})
	if err != nil {
		releaseHistory()
		index.Release()
		bound.close(ctx)
		if reject := projectpaths.StartFolderReject(ctx, err, cwdDisplay); reject != nil {
			return RunOutcome{}, reject
		}
		return RunOutcome{}, nameCatalogAlternates(commandStartError(err), tctx.Host.ExecutableAlternates)
	}
	registry.Lifecycle.OnExit(tctx.Identity.SessionID, handle, releaseHistory)
	if directIPApplied {
		tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleStarted)
	}
	registry.Lifecycle.WatchIndex(tctx.Identity.SessionID, handle, index)
	networkLife := newCommandNetworkLifecycle(tctx, toolName, bound.lease, directIPApplied)
	exitCtx := context.WithoutCancel(ctx)
	registry.Lifecycle.OnExit(tctx.Identity.SessionID, handle, func() { networkLife.complete(exitCtx) })

	finished, awaitErr := registry.Lifecycle.Await(ctx, tctx.Identity.SessionID, handle, budget)
	if awaitErr != nil {
		return RunOutcome{}, errors.Join(awaitErr, stopAwaitedCommand(ctx, registry, tctx.Identity.SessionID, handle))
	}
	snap, err := registry.Snapshot(ctx, tctx.Identity.SessionID, handle, bgprocess.DefaultTailBytes)
	if err != nil {
		return RunOutcome{}, errors.Join(err, stopAwaitedCommand(ctx, registry, tctx.Identity.SessionID, handle))
	}

	out := RunOutcome{
		IsCheck:        tctx.Execution.VerificationCheck,
		SourceRevision: source.Revision, SourceRootDigest: source.Root,
		VerificationStart: verifyStart,
		Finished:          finished,
		Handle:            handle,
		Snapshot:          snap,
		Boundary:          confine.BoundaryOf(confinement),
		IO:                ioParams,
		Cwd:               cwdDisplay,
		Drafts:            drafts,
	}
	if confinement != nil {
		out.NetworkPosture = commandNetworkPosture(tctx, toolName, cmdKey)
	}
	if err := settleForegroundCommand(ctx, registry, ft, tctx, bound, networkLife, failureAttempt, handle, finished, snap, &out); err != nil {
		return RunOutcome{}, err
	}
	tools.CaptureExternalAccess(tctx, out.Network, directIPApplied)
	return out, nil
}

func settleForegroundCommand(
	ctx context.Context,
	registry *bgprocess.Registry,
	ft *CommandFailureTracker,
	tctx tools.ToolContext,
	bound commandForegroundConfine,
	networkLife *commandNetworkLifecycle,
	failureAttempt *commandFailureAttempt,
	handle string,
	finished bool,
	snap bgprocess.Snapshot,
	out *RunOutcome,
) error {
	if finished {
		out.Network = networkLife.complete(ctx)
		out.Refusals = bound.lease.SettledRefusals(ctx)
		out.LeftRunning = networkLife.leftBehind()
		out.SettledProcesses = snap.SettledProcesses
		out.SpillPath = spillCommandOutput(ctx, tctx, snap)
		ft.record(failureAttempt, out.Snapshot.ExitCode == 0)
		out.IndexWatch = registry.Lifecycle.TakeIndexWatch(tctx.Identity.SessionID, handle)
		registry.Lifecycle.Discard(tctx.Identity.SessionID, handle)
		return nil
	}
	out.Refusals = bound.lease.Refusals()
	// Promoted commands retain egress attribution after the tool call.
	if err := registry.Output.Promote(ctx, tctx.Identity.SessionID, handle); err != nil {
		return errors.Join(err, stopAwaitedCommand(ctx, registry, tctx.Identity.SessionID, handle))
	}
	return nil
}

// spillCommandOutput persists the whole screened output when the tail dropped
// some of it; the result names the file, readable by line.
func spillCommandOutput(ctx context.Context, tctx tools.ToolContext, snap bgprocess.Snapshot) string {
	if !snap.OutputScreened || len(snap.Output) <= len(snap.Tail) {
		return ""
	}
	host := strings.TrimSpace(tctx.Host.HostDataDir)
	if host == "" {
		return ""
	}
	return tooloutput.SpillWholeRaw(ctx, host, tooloutput.Screened(snap.Output), tctx.Host.MaxToolSpillBytes).SpillPath
}

func stopAwaitedCommand(ctx context.Context, registry *bgprocess.Registry, sessionID, handle string) error {
	if registry == nil {
		return nil
	}
	reason := bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStopped)
	_, stopErr := registry.Lifecycle.Stop(sessionID, handle, reason)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandCancelCleanupTimeout)
	defer cancel()
	finished, waitErr := registry.Lifecycle.Await(cleanupCtx, sessionID, handle, 0)
	if waitErr == nil && finished {
		registry.Lifecycle.Discard(sessionID, handle)
		return stopErr
	}
	// Promote a process that outlives cancellation cleanup.
	promoteErr := registry.Output.Promote(cleanupCtx, sessionID, handle)
	return errors.Join(stopErr, waitErr, promoteErr)
}

// commandForegroundConfine manages one command's confinement resources.
type commandForegroundConfine struct {
	confinement     *confine.Confinement
	lease           *confine.ActionLease
	directIPApplied bool
}

func (b commandForegroundConfine) close(ctx context.Context) []confine.EgressHost {
	if b.lease == nil {
		return nil
	}
	return b.lease.Close(ctx)
}

// BindAgentLaunch admits the confined launch for an agent-chosen host program
// such as the bundled Git. services are sockets the host serves to that
// program itself, so they need no user capability. release closes its action
// lease.
func BindAgentLaunch(ctx context.Context, tctx tools.ToolContext, subject, commandLine string, services []confine.HostService) (exec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
	bound, err := bindCommandForegroundConfine(ctx, tctx, nil, services, commandLine, subject, true)
	if err != nil {
		return exec.LaunchPlan{}, nil, err
	}
	boundary := confine.BoundaryOf(bound.confinement)
	report := CommandConfinementReport(boundary, "", tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution)
	stage := bgprocess.ProgramStage{Boundary: boundary, Report: report}
	if bound.lease != nil {
		stage.Lease = bound.lease
	}
	settleJob := programstages.Attach(ctx, stage)
	if bound.directIPApplied {
		tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleStarted)
	}
	var releaseOnce sync.Once
	release := func(ctx context.Context, outcome tools.AgentLaunchOutcome) {
		releaseOnce.Do(func() {
			if bound.directIPApplied {
				defer tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleCompleted)
			}
			observeAgentLaunch(ctx, tctx, bound, boundary, settleJob, subject, commandLine, outcome)
		})
	}
	return agentCommandLaunch(tctx, subject, bound.confinement, bound.lease, commandLine), release, nil
}

// observeAgentLaunch settles a native owner's confined launch into the
// command's confinement facts, as an external stage's are: what the kernel
// refused, what the host's own services declined, and whether it failed.
func observeAgentLaunch(ctx context.Context, tctx tools.ToolContext, bound commandForegroundConfine, boundary confine.Boundary, settleJob programstages.Settler, program, commandLine string, outcome tools.AgentLaunchOutcome) {
	settleCtx := context.WithoutCancel(ctx)
	refusals := bound.lease.SettledRefusals(settleCtx)
	if outcome.SuppressSSHSpeculation {
		keepTrust, keepSock := "", ""
		if recovery := outcome.SSHRecovery; recovery != nil {
			switch recovery.Cause {
			case confine.SSHFailureHostKeyUnreadable:
				keepTrust = recovery.TrustPath
			case confine.SSHFailureAgentRequired:
				keepSock = recovery.AgentSocket
			case confine.SSHFailureNone, confine.SSHFailureHostKeyChanged, confine.SSHFailureHostKeyUnverified,
				confine.SSHFailureIdentitiesRequested, confine.SSHFailureRemoteOperation, confine.SSHFailureAgentUnavailable,
				confine.SSHFailurePublicKeyRejected:
			}
		}
		var probed []string
		refusals, probed = filterSSHStageRefusals(refusals, nil, "", keepTrust, keepSock)
		if outcome.SSHRecovery != nil && len(outcome.SSHRecovery.ProbedPaths) == 0 && len(probed) > 0 {
			cp := outcome.SSHRecovery.Clone()
			cp.ProbedPaths = probed
			outcome.SSHRecovery = &cp
		}
	}
	if len(outcome.Refusals) > 0 {
		refusals = refusals.Merge(confine.SandboxRefusals{Refusals: outcome.Refusals})
	}
	network := bound.close(settleCtx)
	var transports []confine.GitTransportObservation
	if outcome.GitTransport != nil && outcome.GitTransport.Cause != "" {
		tr := outcome.GitTransport.Clone()
		if retain := tctx.Effects.RetainGitTransport; retain != nil && tr.ExecutionID != "" {
			if err := retain(settleCtx, tr); err != nil {
				settleJob(bgprocess.StageEnd{Refusals: refusals, Network: network})
				return
			}
		}
		transports = []confine.GitTransportObservation{tr}
	}
	end := bgprocess.StageEnd{Refusals: refusals, Network: network, Transports: transports}
	if !boundary.Applied {
		settleJob(end)
		return
	}
	var failed, succeeded []string
	termination := bgprocess.TerminationExited
	switch {
	case outcome.Failed:
		failed = []string{commandLine}
	case ctx.Err() != nil:
		termination = bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStopped)
	case commandLine != "":
		succeeded = []string{commandLine}
	}
	var sshRecoveries []confine.SSHRecoveryObservation
	if outcome.SSHRecovery != nil && outcome.SSHRecovery.Cause != "" {
		sshRecoveries = []confine.SSHRecoveryObservation{outcome.SSHRecovery.Clone()}
	}
	stamped := confine.StampRefusal("command", tctx.Identity.SessionID, boundary, confine.RefusalContext{
		MediatedNetwork:   network,
		CommandLine:       commandLine,
		Program:           program,
		FailedStages:      failed,
		SucceededStages:   succeeded,
		TerminationReason: string(termination),
		Refusals:          refusals,
		GitTransports:     transports,
		SSHRecoveries:     sshRecoveries,
	})
	end.Programs = stamped.Observation.ProgramRefusals()
	settleJob(end)
	if tctx.Effects.Out == nil {
		return
	}
	tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = tools.ApplyRefusalFacts(out.Facts, stamped)
	})
}

func bindCommandForegroundConfine(
	ctx context.Context,
	tctx tools.ToolContext,
	extraWriteRoots []string,
	services []confine.HostService,
	cmdKey string,
	toolName string,
	confineJob bool,
) (commandForegroundConfine, error) {
	bound := commandForegroundConfine{}
	if confineJob {
		// One confinement result feeds execution and approval facts.
		confReq, tr := tools.ConfineRequestForSpawn(ctx, tctx, extraWriteRoots)
		if tr != nil {
			return commandForegroundConfine{}, tr
		}
		confReq.HostServices = services
		resolved, applied := confine.DefaultConfinement(confReq)
		if resolved != nil {
			resolved.Workspaces.Action = tctx.Host.ActionWorkspace
		}
		bound.confinement = resolved
		if err := confine.RequireApplied(applied); err != nil {
			return commandForegroundConfine{}, err
		}
		confine.LogApplied("command", tctx.Identity.SessionID, bound.confinement)
	}
	bound.directIPApplied = tctx.Direct.DirectIPRequested &&
		bound.confinement != nil &&
		bound.confinement.Network == confine.NetworkDirectIP
	// One lease keeps both descendant accountability and egress attribution
	// alive while the process runs.
	lease, err := confine.BindAction(bound.confinement, commandEgressIdentity(tctx, toolName, cmdKey))
	if err != nil {
		return commandForegroundConfine{}, err
	}
	lease.ReportPersonWaits(ctx)
	bound.lease = lease
	return bound, nil
}

// rejectPwdEnvMismatch rejects conflicting working-directory inputs.
func rejectPwdEnvMismatch(tctx tools.ToolContext, args map[string]any, canonicalCommand, cwd, cwdDisplay string) *toolrejection.ToolReject {
	env, ok := args["env"].(map[string]any)
	if !ok {
		return nil
	}
	v, ok := env["PWD"]
	if !ok {
		return nil
	}
	pwd, ok := v.(string)
	if !ok || pwd == "" {
		return nil
	}
	if !filepath.IsAbs(pwd) {
		pwd = filepath.Join(cwd, pwd)
	}
	pwd = filepath.Clean(pwd)
	if pwd == filepath.Clean(cwd) {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: policycode.CommandPwdNotCwd,
		Data: map[string]any{
			"command": canonicalCommand,
			"cwd":     commandDirDisplay(tctx, cwdDisplay),
			"pwd":     pwd,
		},
	}
}

// commandFolder places a command for the removal of attached folders.
func commandFolder(tctx tools.ToolContext, dir string) bgprocess.Folder {
	return bgprocess.Folder{RootID: tctx.FolderID(dir), Dir: dir}
}

// commandDirDisplay renders a process directory in command display form:
// worker-branch copies stay relative, session areas use $scratch/$output
// variables, attached-root paths qualify by @label off the session folder, and
// a path no folder answers for stays as spelled. A display that is already
// relative passes through unchanged.
func commandDirDisplay(tctx tools.ToolContext, dir string) string {
	if dir == "" || !filepath.IsAbs(dir) {
		return dir
	}
	if rel := enginepaths.RewriteWorkerBranchPaths(dir); rel != "" && !filepath.IsAbs(rel) {
		return rel
	}
	if display := sessionAreaDisplay(tctx, dir); display != "" {
		return display
	}
	if root, _, ok := projectroot.MatchRoot(tctx.Source.Roots, dir); ok {
		return projectroot.Qualify(tctx.Source.Roots, tctx.Source.ActiveRootID, root, dir)
	}
	return dir
}

// sessionAreaDisplay renders an absolute path under the session's scratch or
// output folder as $scratch/... or $output/..., or "" when it belongs to none.
func sessionAreaDisplay(tctx tools.ToolContext, dir string) string {
	canonical := fspath.CanonicalPath(dir)
	if canonical == "" {
		return ""
	}
	display, _ := canonicalSessionAreas(tctx).DisplayAbs(canonical, "$")
	return display
}

func canonicalSessionAreas(tctx tools.ToolContext) projectroot.SessionAreas {
	return projectroot.SessionAreas{
		Scratch: canonicalSessionDir(tctx.Host.SessionScratchDir),
		Output:  canonicalSessionDir(tctx.Host.SessionOutputDir),
	}
}

func canonicalSessionDir(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	return fspath.CanonicalPath(trimmed)
}
