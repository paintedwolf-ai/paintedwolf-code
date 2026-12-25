package terminal

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fzfprogram"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type terminalOpenArgs struct {
	Command string
	Cwd     string
	WinSize lycexec.WinSize
	Env     map[string]string
	Observe TerminalObserveMode
}

// OpenResult is the terminal_open payload with a reference-bearing command.
type OpenResult struct {
	ID       string                  `json:"id"`
	Command  string                  `json:"command,omitempty"`
	Running  bool                    `json:"running"`
	Observe  TerminalObserveMode     `json:"observe"`
	Surface  string                  `json:"surface,omitempty"`
	State    *terminalSnapshotState  `json:"state,omitempty"`
	Snapshot *terminalSnapshotGrid   `json:"snapshot,omitempty"`
	Coverage *terminalScreenCoverage `json:"coverage,omitempty"`
	Delta    *TerminalReadResult     `json:"delta,omitempty"`
	Caption  string                  `json:"caption,omitempty"`
	Mime     string                  `json:"mime,omitempty"`
	Width    int                     `json:"width,omitempty"`
	Height   int                     `json:"height,omitempty"`
	confine.Report
	toolcontract.LaunchDrafts
	Receipt                *surveyreceipt.Receipt      `json:"receipt,omitempty"`
	ChildReceipts          []bgprocess.PTYChildReceipt `json:"child_receipts,omitempty"`
	ChildReceiptsTotal     int                         `json:"child_receipts_total,omitempty"`
	ChildReceiptsTruncated bool                        `json:"child_receipts_truncated,omitempty"`
}

// ListenGrantOwner reads the local-listen grant of a session and announces when
// one can have ended. See fzfhost.ListenGrant.
type ListenGrantOwner struct {
	Current func(ctx context.Context, tctx tools.ToolContext) confine.LocalNetworkGrant
	Watch   func(ended func()) (stop func())
}

type openConfig struct {
	boundary     *sandbox.Boundary
	listenGrant  ListenGrantOwner
	writeHistory fzfhost.HistoryWriter
}

// OpenOption configures optional host dependencies for terminal_open.
type OpenOption func(*openConfig)

// WithBoundary attaches the host sandbox boundary to terminal_open.
func WithBoundary(b *sandbox.Boundary) OpenOption {
	return func(c *openConfig) {
		c.boundary = b
	}
}

// WithListenGrantOwner wires the owner of local-listen grants, so native
// terminal sessions lose a listener with its grant.
func WithListenGrantOwner(owner ListenGrantOwner) OpenOption {
	return func(c *openConfig) {
		c.listenGrant = owner
	}
}

// WithHistoryWriter wires the host write door native fzf --history publishes through.
func WithHistoryWriter(fn fzfhost.HistoryWriter) OpenOption {
	return func(c *openConfig) {
		c.writeHistory = fn
	}
}

// OpenHandler builds the terminal_open handler with its host options.
func OpenHandler(bg *bgprocess.Registry, opts ...OpenOption) tools.ToolHandler {
	var cfg openConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseTerminalOpenArgs(args)
		if err != nil {
			return "", err
		}
		if _, hasPipeline := args["pipeline"]; hasPipeline {
			return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "pipeline_not_supported", "field": "pipeline"})
		}
		plan, err := tctx.CommandPlan(map[string]any{"command": in.Command})
		if err != nil {
			if errors.Is(err, argv.ErrShellMetacharacters) || errors.Is(err, argv.ErrUnterminatedQuote) ||
				errors.Is(err, argv.ErrRedirectionUnsupported) {
				return "", err
			}
			return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": err.Error()})
		}
		stages := plan.Stages
		if len(stages) != 1 {
			// A PTY runs one process; sequences require the command surface.
			return "", commandsurface.ErrSequenceUnsupported
		}
		if !stages[0].Streams.Terminal() {
			// The terminal owns every stream; a file redirection has nowhere to attach.
			return "", &argv.RedirectionError{Issue: argv.IssueSurfaceUnsupported, Operator: argv.RenderRedirects(stages[0].Redirects)}
		}
		cwd, _, err := projectpaths.CommandCwd(ctx, tctx, in.Cwd)
		if err != nil {
			return "", err
		}
		if cwd == "" {
			return "", &toolrejection.ToolReject{Code: policycode.ProjectHasNoRoots}
		}
		if err := tools.ValidateWorkerBranch(ctx, tctx); err != nil {
			return "", err
		}
		// Terminal sessions take no chat write-root overlay.
		confReq, tr := tools.ConfineRequestForSpawn(ctx, tctx, nil)
		if tr != nil {
			return "", tr
		}
		confinement, applied := confine.DefaultConfinement(confReq)
		if err := confine.RequireApplied(applied); err != nil {
			return "", err
		}
		confine.LogApplied(OpenToolName, tctx.Identity.SessionID, confinement)
		egress := confine.EgressCommand{
			OwnedLoopbackPorts: append([]uint16(nil), tctx.Local.OwnedLoopbackPorts...),
			SessionID:          tctx.Identity.SessionID,
			RootSessionID:      tctx.ChatSessionID(),
			ProjectID:          tctx.Identity.ProjectID,
			ProjectDir:         tctx.ActiveRootPath(),
			ToolCallID:         tctx.Identity.ToolCallID,
			ActionID:           tctx.EffectActionID(),
			ToolName:           OpenToolName,
			CommandLine:        in.Command,
		}
		if tctx.Files.PackageExecution != nil {
			egress.DeclaredHosts = append([]string(nil), tctx.Files.PackageExecution.AllowedHosts...)
			egress.ReducedPackageExecution = true
		}
		// A terminal session outlives its call, so the lease keeps its
		// descendants attributable until it closes.
		egressLease, err := confine.BindAction(confinement, egress)
		if err != nil {
			return "", err
		}
		// Every observation reuses this spawn report.
		report := confine.ReportOf(confine.BoundaryOf(confinement)).
			WithLocalNetwork(tools.LocalNetworkGrantOf(tctx))
		if tctx.Files.PackageExecution != nil {
			report = report.WithRemotePackageExecution(tctx.Files.PackageExecution.AllowedHosts, tctx.Files.PackageExecution.ApprovedReadPaths)
		}
		if confinement != nil {
			report.NetworkPosture = confine.PostureString(confine.EffectivePosture(egress))
		}
		profile := tctx.ProfileID()
		hostRunner := hostcmd.NewRunner()
		launch := lycexec.AgentLaunch(lycexec.LaunchAgentCommand, "terminal_open", confinement)
		launch.CurrentAuthority = tools.AgentLaunchAuthority(tctx, confinement, egressLease, egress)
		launch.RecordStart = tctx.Source.RecordViewProcess
		req := hostcmd.Request{
			Launch:     launch,
			ProjectDir: cwd,
			ProfileID:  profile,
			Stages:     stages,
			IOParams:   hostcmd.IOParams{InlineEnv: in.Env},
			PathExtra:  append([]string(nil), tctx.Host.HostResourcePathExtra...),
			ServiceEnv: append([]string(nil), tctx.Host.HostResourceEnv...),
		}
		facts := confine.SpawnFacts{Report: report, Network: egressLease.ObservedHosts, Action: egressLease}
		if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
			egressLease.Close(ctx)
			return "", toolrejection.HeldHandOffReject("terminal_open", err)
		}
		req.Launch.PrepareStage = tctx.ProcessStageDelivery(args, stages, "terminal_open")
		var drafts toolcontract.LaunchDrafts
		req.BeforeStart = func(ctx context.Context) (hostcmd.SourceIdentity, error) {
			var err error
			drafts, err = tools.SaveLaunchDrafts(ctx, tctx)
			return hostcmd.SourceIdentity{}, err
		}
		if stages[0].Name == "fzf" {
			if req.Stages[0].Name, req.Stages[0].Args, err = fzfprogram.Command(stages[0].Args); err != nil {
				egressLease.Close(ctx)
				return "", err
			}
		}
		handle, err := bg.Terminal.StartPTY(
			ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID, tctx.Identity.ProjectID,
			req, hostRunner, in.WinSize, facts,
		)
		if err != nil {
			egressLease.Close(ctx)
			var fzfRef *fzfhost.RefusalError
			if errors.As(err, &fzfRef) {
				return "", &toolrejection.ToolReject{
					Code: fzfRef.Code,
					Data: map[string]any{
						"effect": fzfRef.Effect,
						"reason": fzfRef.Reason,
						"detail": fzfRef.Detail,
					},
				}
			}
			return "", mapTerminalLifecycleReject(err, "")
		}
		ledgerCtx := context.WithoutCancel(ctx)
		bg.Lifecycle.OnExit(tctx.Identity.SessionID, handle, func() {
			hosts := egressLease.Close(ledgerCtx)
			tools.RecordMediatedEgress(ledgerCtx, tctx, OpenToolName, hosts)
		})
		outPayload := OpenResult{
			ID: handle, Command: canonicalCommandEcho(tctx), Running: true,
			Observe: in.Observe, Report: report, LaunchDrafts: drafts,
		}
		switch in.Observe {
		case terminalObserveAck:
		case terminalObserveDelta:
			delta, err := readTerminal(ctx, bg, tctx, OpenToolName, handle, 0, 0, defaultTerminalReadBytes, true)
			if err != nil {
				return "", err
			}
			outPayload.Delta = &delta
			outPayload.Report = delta.Report
			outPayload.Running = delta.Running
		case terminalObserveScreen:
			snap, err := captureTerminalSnapshot(ctx, bg, tctx, OpenToolName, handle, 0, 0, "", true)
			if err != nil {
				return "", err
			}
			attachSnapshotToOpen(&outPayload, snap)
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Process = &api.ToolProcessHandle{Handle: handle, Running: outPayload.Running}
		}
		outPayload.ChildReceipts, outPayload.ChildReceiptsTotal, outPayload.ChildReceiptsTruncated = bg.Terminal.DrainPTYChildReceipts(tctx.Identity.SessionID, handle)
		out, _ := literaljson.Marshal(outPayload)
		return string(out), nil
	}
}

// canonicalCommandEcho returns the reference-bearing command line.
func canonicalCommandEcho(tctx tools.ToolContext) string {
	command, _ := tctx.Effects.CanonicalArgs["command"].(string)
	return strings.TrimSpace(command)
}

func attachSnapshotToOpen(out *OpenResult, snap SnapshotResult) {
	state := snap.State
	grid := snap.Snapshot
	out.Surface = snap.Surface
	out.State = &state
	out.Snapshot = &grid
	coverage := snap.Coverage
	out.Coverage = &coverage
	out.Caption = snap.Caption
	out.Mime = snap.Mime
	out.Width = snap.Width
	out.Height = snap.Height
	receipt := snap.Receipt
	out.Receipt = &receipt
	if snap.Report != nil {
		out.Report = *snap.Report
	}
	out.Running = snap.State.Running
}

func parseTerminalOpenArgs(args map[string]any) (terminalOpenArgs, error) {
	cmd, _ := args["command"].(string)
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return terminalOpenArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "missing_command"})
	}
	out := terminalOpenArgs{Command: cmd}
	if c, ok := args["cwd"].(string); ok {
		out.Cwd = strings.TrimSpace(c)
	}
	if raw, exists := args["winsize"]; exists {
		winSize, ok := raw.(map[string]any)
		if !ok {
			return terminalOpenArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "winsize_must_be_object"})
		}
		cols, colsOK := winSize["cols"].(float64)
		rows, rowsOK := winSize["rows"].(float64)
		if !colsOK || !rowsOK || cols != float64(int(cols)) || rows != float64(int(rows)) || cols < 1 || rows < 1 || cols > maxTerminalColumns || rows > maxTerminalRows {
			return terminalOpenArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "winsize_out_of_range"})
		}
		out.WinSize = lycexec.WinSize{Cols: uint16(cols), Rows: uint16(rows)}
	}
	if raw, ok := args["env"].(map[string]any); ok && len(raw) > 0 {
		env := make(map[string]string, len(raw))
		for k, v := range raw {
			s, ok := v.(string)
			if !ok {
				return terminalOpenArgs{}, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "env_values_must_be_strings"})
			}
			env[k] = s
		}
		if err := lycexec.ValidateInlineEnv(env); err != nil {
			return terminalOpenArgs{}, err
		}
		out.Env = env
	}
	observe, err := parseTerminalObserve(args)
	if err != nil {
		return terminalOpenArgs{}, err
	}
	out.Observe = observe
	return out, nil
}
