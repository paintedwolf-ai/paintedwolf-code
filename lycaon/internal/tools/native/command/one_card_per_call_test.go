package command_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandprogram/commandprogramtest"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type pipelineCheckpointMgr struct {
	hitl.CheckpointManager
	mu          sync.Mutex
	plans       []*hitl.ApprovalPlan
	requests    []hitl.CheckpointRequest
	gate        *settings.RuleApprovalGate
	directIP    *approvalstate.DirectIPCapabilityRuntime
	writeRootRT *approvalstate.SandboxPathGrantRuntime
	readPathRT  *approvalstate.SandboxPathGrantRuntime
	decline     bool
	// once answers for the shown action alone, without a grant for the chat.
	once bool
	// answer picks how far the yes to one card reaches.
	answer func(plan *hitl.ApprovalPlan) hitl.ApprovalOptionRung
	// whileOpen runs between a card's request and its answer.
	whileOpen func()
}

func (m *pipelineCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	plan := req.ApprovalPlan
	if plan == nil {
		compiled, err := hitl.CompileCheckpointApprovalPlan(req)
		if err != nil {
			return nil, err
		}
		plan = compiled
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("pcp-%d", len(m.plans)+1)
	m.plans = append(m.plans, plan)
	m.requests = append(m.requests, req)
	return &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusPending}, nil
}

func (m *pipelineCheckpointMgr) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	whileOpen := m.whileOpen
	m.whileOpen = nil
	m.mu.Unlock()
	if whileOpen != nil {
		whileOpen()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.decline {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusRejected,
			ResolvedBy:   "human",
			Result:       &hitl.DecisionResult{Approved: false, OptionID: "deny"},
		}, nil
	}
	idx := len(m.plans) - 1
	plan := m.plans[idx]
	req := m.requests[idx]
	var chosen hitl.ApprovalOption
	found := false
	rung := hitl.ApprovalRungChat
	if m.answer != nil {
		rung = m.answer(plan)
	}
	for _, opt := range plan.Options {
		if !m.once && !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove && opt.Rung == rung {
			chosen, found = opt, true
			break
		}
	}
	if !found {
		for _, opt := range plan.Options {
			if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove {
				chosen, found = opt, true
				break
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("no affirmative option in plan %s", plan.ID)
	}
	for _, delta := range chosen.Authority {
		if delta.Kind == hitl.AuthorityGrant && m.gate != nil && delta.Grant != nil {
			grant := *delta.Grant
			grant.GrantedByPersonID = "person"
			_, _ = m.gate.ApplyGrant(grant)
		}
	}
	_ = req
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       api.CheckpointStatusApproved,
		ResolvedBy:   "human",
		Result:       &hitl.DecisionResult{Approved: true, OptionID: chosen.ID},
	}, nil
}

func (m *pipelineCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}
func (m *pipelineCheckpointMgr) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (m *pipelineCheckpointMgr) cardCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.plans)
}

func newPipelineApprovalFixture(t *testing.T) (*askComposedFixture, *pipelineCheckpointMgr) {
	t.Helper()
	return newPipelineApprovalFixtureWith(t, nil, nil)
}

// newPipelineApprovalFixtureWith adds device approval rules and extra profile
// tools to the pipeline fixture.
func newPipelineApprovalFixtureWith(t *testing.T, rules []settings.ApprovalRule, extraTools []string) (*askComposedFixture, *pipelineCheckpointMgr) {
	t.Helper()
	admissiontest.Enable(t)
	af := newAskComposedFixture(t)
	af.askMode = false
	af.sessionMode = api.SessionModeAgent

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	if len(rules) > 0 {
		testutil.FailErr(t, "save approval rules", store.PutGlobal(settings.ApprovalConfig{Posture: store.Posture(), Rules: rules}))
	}
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)

	allowedTools := map[string]bool{
		"command": true, "read": true, "write": true, "http_request": true,
	}
	for _, tool := range extraTools {
		allowedTools[tool] = true
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: "fixture", Tools: allowedTools, CommandEffects: toolcontract.AllCommandEffects() | toolcontract.AllCommandTokens(),
		RecordWriteOperations: recordcommitstest.Operations(),
	}})
	af.Boundary, af.Runtime.Boundary = boundary, boundary
	testutil.FailErr(t, "register command entry", af.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return af.Runtime.Run(ctx, "command", args, tc)
	}))
	// A rule names the tool a program runs as, which it does only while the
	// registry offers that tool.
	for _, tool := range extraTools {
		if _, exists := af.Runtime.Registry.Operation(tool); exists || tool == "command" {
			continue
		}
		if toolcontract.IsCommandOperation(tool) {
			testutil.FailErr(t, "register "+tool+" operation", af.Runtime.Registry.RegisterOperation(tool))
			continue
		}
		testutil.FailErr(t, "register "+tool+" owner", af.Runtime.Registry.Register(tool, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "", errors.New("structured tool is not exercised")
		}))
	}
	exec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate),
		af.Runtime.Registry,
		"fixture",
	)
	exec.SetProgramEntry("command", nil)

	directIPRT := approvalstate.NewDirectIPCapabilityRuntime(approvalGate)
	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRootRT.SetPathGrantsSource(approvalGate.PathGrants, pathgrant.AccessWrite)
	readPathRT := approvalstate.NewSandboxPathGrantRuntime()
	readPathRT.SetPathGrantsSource(approvalGate.PathGrants, pathgrant.AccessRead)
	mgr := &pipelineCheckpointMgr{
		gate:        approvalGate,
		directIP:    directIPRT,
		writeRootRT: writeRootRT,
		readPathRT:  readPathRT,
	}
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
	exec.Capabilities.SetDirectIPCapabilityRuntime(directIPRT)
	exec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureStrict })
	exec.Secrets.SetSecretExposureSource(func(context.Context, string) (bool, error) { return false, nil })

	writeBroker := &session.WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr,
		Runtime:     writeRootRT,
		ReadRuntime: readPathRT,
		Authority:   approvalGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	exec.Boundary.SetSessionWriteRootOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return writeRootRT.SessionWriteRoots(chat, testdbseed.DefaultProjectID)
	})
	exec.Boundary.SetSessionReadPathOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return readPathRT.SessionWriteRoots(chat, testdbseed.DefaultProjectID)
	})
	exec.Boundary.SetWriteRootPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, proposed string) (toolexecution.PathPreflightResult, error) {
		res, err := writeBroker.Authorize(ctx, command.SandboxWriteRootAsk{
			SessionID:         tc.Identity.SessionID,
			ParentSessionID:   tc.Identity.ParentSessionID,
			ProjectID:         tc.Identity.ProjectID,
			ToolCallID:        tc.Identity.ToolCallID,
			ProjectDir:        tc.ActiveRootPath(),
			ToolName:          tool,
			Command:           fmt.Sprintf("%v", args["command"]),
			ProposedWriteRoot: proposed,
		})
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{Authorized: res.Authorized, DenialCause: res.DenialCause}, nil
	})
	exec.Boundary.SetReadPathPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, proposed string) (toolexecution.PathPreflightResult, error) {
		res, err := writeBroker.AuthorizeRead(ctx, command.SandboxReadPathAsk{
			SessionID:        tc.Identity.SessionID,
			ParentSessionID:  tc.Identity.ParentSessionID,
			ProjectID:        tc.Identity.ProjectID,
			ToolCallID:       tc.Identity.ToolCallID,
			ProjectDir:       tc.ActiveRootPath(),
			ToolName:         tool,
			Command:          fmt.Sprintf("%v", args["command"]),
			ProposedReadPath: proposed,
		})
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{Authorized: res.Authorized, DenialCause: res.DenialCause}, nil
	})
	af.Runtime.Executor = exec

	origOwners := af.Runtime.Owners
	af.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := origOwners(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		owners.Natives["tail"] = tailPipeOperation()
		return owners, nil
	}

	return af, mgr
}

func tailPipeOperation() command.NativeOperation {
	spec := catalogSpec("tail")
	return command.NativeOperation{
		Tool: "read",
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
			bound, err := commandprogram.CatalogBinder{}.Bind(spec, req.Argv)
			if err != nil {
				return command.NativePrepared{}, err
			}
			return command.NativePrepared{
				Mode:   "read",
				Review: bound.Review("read"),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					var buf bytes.Buffer
					if streams.Input != nil {
						_, _ = io.Copy(&buf, streams.Input)
					}
					if streams.Output != nil {
						_, _ = streams.Output.Write(buf.Bytes())
					}
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
				},
			}, nil
		},
	}
}

// TestPipelineDeclarationsRaiseOneCardPerCall verifies one card per call across the fixed
// dev-store `swift build 2>&1 | tail -n 30` call (iter == 0)
// and generated pipelines of 2–5 steps combining declared write roots, read
// paths, direct network, known hosts, and host execution — checking both
// approval (at most one card) and decline (refused once, zero grants installed).
func TestPipelineDeclarationsRaiseOneCardPerCall(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("ONE_CARD_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse ONE_CARD_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))
	binDir := t.TempDir()
	swiftBin := filepath.Join(binDir, "swift")
	testutil.FailErr(t, "write fake swift", os.WriteFile(swiftBin, []byte("#!/bin/sh\necho \"Build complete!\"\n"), 0755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for iter := 0; iter < 16; iter++ {
		af, mgr := newPipelineApprovalFixture(t)
		var (
			steps         int
			pipelineCmd   string
			numWriteRoots int
			numReadPaths  int
			withDirectIP  bool
			withKnownHost bool
			withHostExec  bool
			args          map[string]any
		)

		if iter == 0 {
			// Fixed first draw: dev-store `swift build 2>&1 | tail -n 30` with two write_root dirs.
			steps = 2
			pipelineCmd = "swift build 2>&1 | tail -n 30"
			numWriteRoots = 2
			t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
			swiftpmDir := filepath.Join(t.TempDir(), "swiftpm")
			tempItemsDir := filepath.Join(t.TempDir(), "TemporaryItems")
			testutil.FailErr(t, "mkdir swiftpm", os.MkdirAll(swiftpmDir, 0700))
			testutil.FailErr(t, "mkdir TemporaryItems", os.MkdirAll(tempItemsDir, 0700))
			args = map[string]any{
				"command": pipelineCmd,
				"capability_request": map[string]any{
					"write_root": []any{swiftpmDir, tempItemsDir},
				},
			}
		} else {
			steps = 2 + rng.Intn(4) // 2 to 5 steps
			parts := make([]string, 0, steps)
			parts = append(parts, fmt.Sprintf("swift build --step-%d", iter))
			for s := 1; s < steps; s++ {
				if rng.Intn(2) == 0 {
					parts = append(parts, "tail -n 10")
				} else {
					parts = append(parts, "cat")
				}
			}
			pipelineCmd = strings.Join(parts, " | ")

			numWriteRoots = rng.Intn(3)
			numReadPaths = rng.Intn(3)
			withDirectIP = rng.Intn(2) == 1
			withKnownHost = withDirectIP && rng.Intn(2) == 1
			withHostExec = rng.Intn(2) == 1

			capReq := map[string]any{}
			if numWriteRoots > 0 {
				roots := make([]any, 0, numWriteRoots)
				for i := 0; i < numWriteRoots; i++ {
					dir := filepath.Join(t.TempDir(), fmt.Sprintf("pw-%d-%d", iter, i))
					testutil.FailErr(t, "mkdir write root", os.MkdirAll(dir, 0700))
					roots = append(roots, dir)
				}
				capReq["write_root"] = roots
			}
			if numReadPaths > 0 {
				paths := make([]any, 0, numReadPaths)
				for i := 0; i < numReadPaths; i++ {
					file := filepath.Join(t.TempDir(), fmt.Sprintf("pr-%d-%d.txt", iter, i))
					testutil.FailErr(t, "write read file", os.WriteFile(file, []byte("data"), 0600))
					paths = append(paths, file)
				}
				capReq["read_path"] = paths
			}
			if withDirectIP {
				t.Setenv("LYCAON_SANDBOX_NETWORK", "")
				dip := map[string]any{}
				if withKnownHost {
					dip["declared_destinations"] = []any{fmt.Sprintf("pipe-%d.example.test", iter)}
				}
				capReq["direct_ip"] = dip
			} else {
				t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
			}
			if withHostExec {
				capReq["host_execution"] = true
			}

			args = map[string]any{"command": pipelineCmd}
			if len(capReq) > 0 {
				args["capability_request"] = capReq
			}
		}

		out, err := af.Invoke(t, t.Context(), "command", args, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			return af.Runtime.Executor.Invoke(ctx, "command", callArgs, tc)
		})
		if err != nil {
			var detail any
			if tr := toolrejection.AsToolReject(err); tr != nil {
				detail = tr.Data
			}
			t.Fatalf("seed=%d iter=%d steps=%d (write=%d read=%d directIP=%v host=%v hostExec=%v): invoke error: %v (data=%+v)",
				seed, iter, steps, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, err, detail)
		}
		cards := mgr.cardCount()
		if cards > 1 {
			t.Fatalf("one-card violation seed=%d iter=%d steps=%d (write=%d read=%d directIP=%v host=%v hostExec=%v): raised %d cards before run, want <= 1",
				seed, iter, steps, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, cards)
		}
		if iter == 0 {
			if !strings.Contains(out, "Build complete!") {
				t.Fatalf("unexpected dev-store pipeline output: %q", out)
			}
			if cards != 1 || len(mgr.plans[0].PathSubjects) != 2 {
				t.Fatalf("dev-store swift build | tail draw raised %d cards with %d path subjects, want 1 card with 2 path subjects",
					cards, len(mgr.plans[0].PathSubjects))
			}
		}

		// Decline path: whenever a card was raised, declining refuses once and installs zero grants.
		if cards == 1 {
			afDecline, mgrDecline := newPipelineApprovalFixture(t)
			if withDirectIP {
				t.Setenv("LYCAON_SANDBOX_NETWORK", "")
			} else {
				t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
			}
			mgrDecline.decline = true
			var declineSessionID string
			if _, declineErr := afDecline.Invoke(t, t.Context(), "command", args, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
				declineSessionID = tc.ChatSessionID()
				return afDecline.Runtime.Executor.Invoke(ctx, "command", callArgs, tc)
			}); declineErr == nil {
				t.Fatalf("seed=%d iter=%d: declined pipeline call succeeded", seed, iter)
			}
			if got := mgrDecline.cardCount(); got != 1 {
				t.Fatalf("seed=%d iter=%d: declined pipeline call raised %d cards, want 1", seed, iter, got)
			}
			if len(mgrDecline.writeRootRT.SessionWriteRoots(declineSessionID, testdbseed.DefaultProjectID)) != 0 {
				t.Fatalf("seed=%d iter=%d: declined pipeline call installed write_root grant", seed, iter)
			}
			if len(mgrDecline.readPathRT.SessionWriteRoots(declineSessionID, testdbseed.DefaultProjectID)) != 0 {
				t.Fatalf("seed=%d iter=%d: declined pipeline call installed read_path grant", seed, iter)
			}
		}
	}
}

// loweredPolicyForms place one program in each grammar position the
// dispatcher reaches: simple, pipeline, list, subshell, command substitution,
// conditional, loop and function body.
var loweredPolicyForms = []string{
	"%s",
	"echo ok | %s",
	"true && %s",
	"( %s )",
	`echo "$(%s)"`,
	"if true; then %s; fi",
	"for _ in 1; do %s; done",
	"f() { %s; }; f",
}

// TestLoweredToolPolicyRaisesOneCardPerCall drives real command calls through the
// dispatcher for every cataloged native program. Tool policy on the identity a
// program runs as, on the command entry, or on both, with or without a declared
// capability, raises at most one card for the call; a deny on a reached
// identity refuses before any card and before that operation runs.
func TestLoweredToolPolicyRaisesOneCardPerCall(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("ONE_CARD_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse ONE_CARD_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))
	programs, err := commandprogramtest.NativePrograms()
	testutil.FailErr(t, "catalog native programs", err)
	var identities []string
	seen := map[string]bool{}
	for _, p := range programs {
		if !seen[p.Tool] {
			seen[p.Tool] = true
			identities = append(identities, p.Tool)
		}
	}

	for i, prog := range programs {
		if prog.Tool == "command" || sessionPrograms[prog.Command] {
			continue
		}
		form := loweredPolicyForms[rng.Intn(len(loweredPolicyForms))]
		effect := settings.ApprovalEffectAsk
		if rng.Intn(3) == 0 {
			effect = settings.ApprovalEffectDeny
		}
		var patterns []string
		switch rng.Intn(4) {
		case 0:
			patterns = []string{"command"}
		case 1:
			patterns = []string{"command", prog.Tool}
		default:
			patterns = []string{prog.Tool}
		}
		rules := make([]settings.ApprovalRule, 0, len(patterns))
		for _, p := range patterns {
			rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: p, Effect: effect})
		}
		d := loweredPolicyDraw{index: i, seed: seed, prog: prog, form: form, effect: effect,
			patterns: patterns, rules: rules, identities: identities, directIP: rng.Intn(2) == 0}
		// Each draw is a subtest so its fixture and database close with it.
		t.Run(fmt.Sprintf("%d-%s", i, prog.Command), d.run)
	}
}

// sessionPrograms act on the session's processes. The program entry binds them
// to its live jobs, so no stub can stand in for their owner, and each reviews
// the processes it resolved.
var sessionPrograms = map[string]bool{"ps": true, "pgrep": true, "lsof": true, "kill": true, "pkill": true}

type loweredPolicyDraw struct {
	index      int
	seed       int64
	prog       commandprogramtest.NativeProgram
	form       string
	effect     settings.ApprovalEffect
	patterns   []string
	rules      []settings.ApprovalRule
	identities []string
	directIP   bool
}

func (d loweredPolicyDraw) run(t *testing.T) {
	// Allowed twin: verify the generated form actually reaches d.prog.Command / d.prog.Tool
	// without any policy rule so a silent refusal or unregistered owner cannot mask policy tests.
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	allowAF, allowMgr := newPipelineApprovalFixtureWith(t, nil, d.identities)
	allowReached := stubNativeOwners(allowAF, d.prog)
	allowOperand := filepath.Join(allowAF.Dir, fmt.Sprintf("operand-%d", d.index))
	testutil.FailErr(t, "seed allowed operand", os.WriteFile(allowOperand, []byte("ok\n"), 0o600))
	commandInvocation := func(operand string) string {
		if d.prog.Command == "fzf" {
			return d.prog.Command + " -f ok"
		}
		return d.prog.Command + " " + operand
	}
	allowLine := fmt.Sprintf(d.form, commandInvocation(allowOperand))
	_, allowErr := allowAF.Invoke(t, t.Context(), "command", map[string]any{"command": allowLine}, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
		return allowAF.Runtime.Executor.Invoke(ctx, "command", callArgs, tc)
	})
	if allowErr != nil || allowMgr.cardCount() != 0 || allowReached.count(d.prog.Tool) == 0 || allowReached.commandCount(d.prog.Command) == 0 {
		t.Fatalf("allowed twin seed=%d program=%q tool=%s line=%q: err=%v cards=%d toolCount=%d cmdCount=%d",
			d.seed, d.prog.Command, d.prog.Tool, allowLine, allowErr, allowMgr.cardCount(), allowReached.count(d.prog.Tool), allowReached.commandCount(d.prog.Command))
	}

	af, mgr := newPipelineApprovalFixtureWith(t, d.rules, d.identities)
	// The fixture denies the network; a declared direct connection needs a host
	// that can grant one.
	if d.directIP {
		t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	}
	reached := stubNativeOwners(af, d.prog)
	// Operands stay inside the project: a path reached only when a stage
	// runs is decided by the frame that resolves it, on its own path card.
	operand := filepath.Join(af.Dir, fmt.Sprintf("operand-%d", d.index))
	testutil.FailErr(t, "seed policy operand", os.WriteFile(operand, []byte("ok\n"), 0o600))
	line := fmt.Sprintf(d.form, commandInvocation(operand))
	args := map[string]any{"command": line}
	if d.directIP {
		args["capability_request"] = map[string]any{"direct_ip": map[string]any{}}
	}
	_, invokeErr := af.Invoke(t, t.Context(), "command", args, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
		return af.Runtime.Executor.Invoke(ctx, "command", callArgs, tc)
	})

	draw := fmt.Sprintf("seed=%d program=%q tool=%s line=%q rules=%v effect=%s directIP=%v", d.seed, d.prog.Command, d.prog.Tool, line, d.patterns, d.effect, d.directIP)
	cards := mgr.cardCount()
	if cards > 1 {
		t.Errorf("one-card violation %s: %d cards for one call (%s), err=%v", draw, cards, cardTitles(mgr), invokeErr)
	}
	if d.effect == settings.ApprovalEffectAsk {
		// A program that changes files is asked about by its owner, on the
		// changes it prepared. The stub has no owner behind it, so a card here
		// comes from a declared capability or from a rule on the entry that
		// also decides the form's echo or true stage.
		wantCards := 1
		otherStage := strings.Contains(d.form, "echo") || strings.Contains(d.form, "true")
		if toolcontract.ChangesFiles(d.prog.Tool) && !d.directIP && !(otherStage && slices.Contains(d.patterns, "command")) {
			wantCards = 0
		}
		if invokeErr != nil || cards != wantCards || reached.count(d.prog.Tool) == 0 || reached.commandCount(d.prog.Command) == 0 {
			t.Fatalf("%s: ask policy: err=%v cards=%d toolCount=%d cmdCount=%d, want nil err, %d card, and executed native op",
				draw, invokeErr, cards, reached.count(d.prog.Tool), reached.commandCount(d.prog.Command), wantCards)
		}
	}
	if d.effect == settings.ApprovalEffectDeny {
		if reached.count(d.prog.Tool) > 0 || reached.commandCount(d.prog.Command) > 0 {
			t.Fatalf("%s: denied identity %s (%s) ran", draw, d.prog.Tool, d.prog.Command)
		}
		if reject := toolrejection.AsToolReject(invokeErr); reject == nil || cards != 0 {
			t.Fatalf("%s: denied policy: err=%v reject=%+v cards=%d, want typed refusal with 0 cards", draw, invokeErr, reject, cards)
		}
	}
}

func cardTitles(mgr *pipelineCheckpointMgr) string {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	titles := make([]string, 0, len(mgr.plans))
	for i, plan := range mgr.plans {
		items := make([]string, 0, len(plan.Subject.Targets))
		for _, target := range plan.Subject.Targets {
			items = append(items, fmt.Sprintf("%s:%v", target.Kind, target.Details["tool"]))
		}
		tool := ""
		if action := mgr.requests[i].ProposedAction; action != nil {
			tool = action.Invocation.Tool
		}
		var cited []string
		if decision := mgr.requests[i].Decision; decision != nil {
			for _, fact := range decision.Cited {
				cited = append(cited, fact.Key+"="+fact.Value)
			}
		}
		titles = append(titles, fmt.Sprintf("%q tool=%s items=%v cited=%v", plan.Subject.Title, tool, items, cited))
	}
	return strings.Join(titles, " | ")
}

type reachedNatives struct {
	mu       sync.Mutex
	tools    map[string]int
	commands map[string]int
}

func (r *reachedNatives) count(tool string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools[tool]
}

func (r *reachedNatives) commandCount(cmd string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commands[cmd]
}

// stubNativeOwners keeps every native owner's real binding and review and
// replaces only its effect, so admission is exercised without side effects.
// For cataloged programs not registered by the ask fixture (e.g. head), it
// installs a stub owner bound to prog.Tool so every catalog form reaches
// native policy evaluation.
func stubNativeOwners(af *askComposedFixture, prog commandprogramtest.NativeProgram) *reachedNatives {
	reached := &reachedNatives{tools: map[string]int{}, commands: map[string]int{}}
	inner := af.Runtime.Owners
	af.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := inner(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		// A subcommand is dispatched through its umbrella command's owner.
		if _, exists := owners.Natives[prog.Command]; !exists {
			cmdName := prog.Command
			toolName := prog.Tool
			ownerName, _, _ := strings.Cut(cmdName, " ")
			mode := ""
			if spec := catalogSpec(cmdName); len(spec.Effects) > 0 {
				mode = spec.Effects[0].Mode
			}
			owners.Natives[ownerName] = command.NativeOperation{
				Tool: toolName,
				Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
					return command.NativePrepared{
						Tool:    toolName,
						Command: cmdName,
						Mode:    mode,
						Review:  commandprogram.ArgvReview{Command: cmdName},
						Invoke: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
							return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
						},
					}, nil
				},
			}
		}
		for name, op := range owners.Natives {
			cmdName := name
			prepare := op.Prepare
			if prepare == nil {
				continue
			}
			op.Prepare = func(ctx context.Context, p *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := prepare(ctx, p, d, req)
				if err != nil || prepared.Invoke == nil {
					return prepared, err
				}
				tool := prepared.Tool
				if tool == "" {
					tool = op.Tool
				}
				ran := cmdName
				if prepared.Command != "" {
					ran = prepared.Command
				}
				prepared.Invoke = func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					reached.mu.Lock()
					reached.tools[tool]++
					reached.commands[ran]++
					reached.mu.Unlock()
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
				}
				return prepared, nil
			}
			owners.Natives[name] = op
		}
		return owners, nil
	}
	return reached
}

// A card covers the stages it showed. One whose words only the run decides is
// asked about when reached, once for the same action.
func TestCardCoversOnlyTheStagesItShowed(t *testing.T) {
	for name, tc := range map[string]struct {
		line  string
		cards int
	}{
		"all known":           {"cat a.txt; cat 'b.txt'; eval 'cat a.txt'", 1},
		"pattern":             {"cat a.txt; cat *.txt", 2},
		"variable":            {"cat a.txt; F=b.txt; cat $F", 2},
		"same action again":   {"for i in 1 2 3; do F=b.txt; cat $F; done", 1},
		"variable shown once": {"cat b.txt; F=b.txt; cat $F", 1},
		"built by eval":       {`cat a.txt; F=b.txt; eval "cat $F"`, 2},

		// A stage belongs to the directory its text gives.
		"written directory":         {"cat a.txt; cd sub; cat a.txt; cd ..; cat a.txt", 1},
		"subshell directory":        {"(cd sub; cat a.txt); D=$(cd sub && pwd); cat a.txt | cat -n; cat a.txt", 1},
		"pipeline sides":            {"cd sub | cat a.txt; cat a.txt | cd sub; cat a.txt", 1},
		"background directory":      {"cd sub & wait; cat a.txt", 1},
		"words from a directory":    {"for i in $(cd sub; pwd); do cat a.txt; done", 1},
		"function not yet called":   {"f() { cd sub; }; cat a.txt", 1},
		"back to the last one":      {"cd sub; cat a.txt; cd -; cat a.txt", 1},
		"directory from a variable": {`cat a.txt; D=sub; cd "$D"; cat a.txt`, 2},
		"directory after a loop":    {"for i in 1 2; do cat a.txt; cd sub; done; cat a.txt", 1},
		"directory of a function":   {"f() { cat a.txt; }; f; cd sub; f", 2},
		"written directory missing": {"cd none; cat a.txt", 2},

		// One answer covers the program's further stages.
		"loop over files":     {`for f in *.txt; do cat "$f"; done`, 1},
		"loop and written":    {`cat a.txt; for f in *.txt; do cat "$f"; done; cat $f`, 2},
		"loop, other program": {`sleep 60 & for f in *.txt; do cat "$f"; kill %${f:+1}; done; true`, 2},
		"stops":               {"sleep 60 & sleep 61 & for j in 1 2; do kill %$j; done", 2},
	} {
		t.Run(name, func(t *testing.T) {
			af, mgr := newPipelineApprovalFixtureWith(t, []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: "cat", Effect: settings.ApprovalEffectAsk},
				{Category: settings.ApprovalCategoryTool, Pattern: "kill", Effect: settings.ApprovalEffectAsk},
			}, nil)
			mgr.once = true
			testutil.FailErr(t, "make sub", os.Mkdir(filepath.Join(af.Dir, "sub"), 0o700))
			for _, file := range []string{"a.txt", "b.txt", "sub/a.txt"} {
				testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(af.Dir, file), []byte("text\n"), 0o600))
			}
			out, err := af.Invoke(t, t.Context(), "command", map[string]any{"command": tc.line}, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
				return af.Runtime.Executor.Invoke(ctx, "command", args, call)
			})
			testutil.FailErr(t, "run "+tc.line, err)
			if got := decodeOutcome(t, out); got.Status != 0 {
				t.Fatalf("%s = %+v", tc.line, got)
			}
			if got := mgr.cardCount(); got != tc.cards {
				t.Errorf("cards = %d, want %d: %s", got, tc.cards, cardTitles(mgr))
			}
		})
	}
}

// reviewChanges has program put its change of its last operand through the review
// of file changes, as the owner of a real change does, and leaves the file.
func reviewChanges(af *askComposedFixture, program string, removes bool) {
	inner := af.Runtime.Owners
	af.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := inner(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		op := owners.Natives[program]
		prepare := op.Prepare
		op.Prepare = func(ctx context.Context, p *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := prepare(ctx, p, d, req)
			prepared.Invoke = func(ctx context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				path := filepath.Join(p.Directory(), req.Argv[len(req.Argv)-1].Value)
				if err := tc.ReviewFileChanges(ctx, tools.FileChange{Path: path, Removes: removes}); err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
				}
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
			}
			return prepared, err
		}
		owners.Natives[program] = op
		return owners, nil
	}
}

// An answer about the whole command holds for the files its stages change. A
// rule about the change itself asks for each change, wherever it happens.
func TestWholeCommandAnswerHoldsForFileChanges(t *testing.T) {
	ask := func(names ...string) (rules []settings.ApprovalRule) {
		for _, name := range names {
			rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: name, Effect: settings.ApprovalEffectAsk})
		}
		return rules
	}
	for name, tc := range map[string]struct {
		rules []settings.ApprovalRule
		line  string
		cards int
	}{
		"whole command":                {ask("command"), "cat a.txt; rm b.txt", 1},
		"every tool":                   {ask("*"), "cat a*; rm b.txt", 1},
		"whole command and change":     {ask("command", "rm"), "cat a.txt; rm b.txt", 2},
		"whole command and later read": {ask("command", "cat"), "cat a*; rm b.txt", 2},
		"nothing but changes":          {ask("command"), "rm a.txt && rm b.txt", 1},
		"a change in a loop":           {ask("command"), "for f in a.txt b.txt; do rm $f; done", 1},
		"a single change":              {ask("command", "rm"), "rm b.txt", 1},
		"a rule about each change":     {ask("command", "rm"), "rm a.txt && rm b.txt", 2},
		"changes in two directories":   {ask("rm"), `rm b.txt; D=sub; cd "$D"; rm b.txt`, 2},
	} {
		t.Run(name, func(t *testing.T) {
			af, mgr := newPipelineApprovalFixtureWith(t, tc.rules, []string{"delete"})
			mgr.once = true
			reviewChanges(af, "rm", true)
			testutil.FailErr(t, "make sub", os.Mkdir(filepath.Join(af.Dir, "sub"), 0o700))
			for _, file := range []string{"a.txt", "b.txt", "sub/b.txt"} {
				testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(af.Dir, file), []byte("text\n"), 0o600))
			}
			out, err := af.Invoke(t, t.Context(), "command", map[string]any{"command": tc.line}, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
				return af.Runtime.Executor.Invoke(ctx, "command", args, call)
			})
			testutil.FailErr(t, "run "+tc.line, err)
			if got := decodeOutcome(t, out); got.Status != 0 {
				t.Fatalf("%s = %+v", tc.line, got)
			}
			if got := mgr.cardCount(); got != tc.cards {
				t.Errorf("cards = %d, want %d: %s", got, tc.cards, cardTitles(mgr))
			}
		})
	}
}

// A rule on a command's name holds whichever program of that name runs: the
// host's own, or the installed one for a form the host's own does not support.
func TestARuleOnACommandHoldsForItsInstalledProgram(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"rg", "git"} {
		testutil.FailErr(t, "write the installed "+name, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho installed\n"), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for line, rule := range map[string]string{
		"rg text a.txt":                                     "rg",
		"rg --not-a-version-1-option text a.txt":            "rg",
		"external -- rg text a.txt":                         "rg",
		"git -P commit -m text":                             "git commit",
		"external -- git --git-dir=.git push":               "git push",
		"env rg --not-a-version-1-option text a.txt":        "rg",
		"external -- env rg text a.txt":                     "rg",
		"timeout 60 rg --not-a-version-1-option text a.txt": "rg",
		"nohup git -P commit -m text":                       "git commit",
	} {
		for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
			t.Run(string(effect)+" "+line, func(t *testing.T) {
				af, mgr := newPipelineApprovalFixtureWith(t, []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: rule, Effect: effect}}, nil)
				mgr.once = true
				testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(af.Dir, "a.txt"), []byte("text\n"), 0o600))
				out, err := af.Invoke(t, t.Context(), "command", map[string]any{"command": line}, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
					return af.Runtime.Executor.Invoke(ctx, "command", args, call)
				})
				var got command.ProgramOutcome
				if err == nil {
					got = decodeOutcome(t, out)
				}
				if effect == settings.ApprovalEffectAsk {
					if err != nil || got.Status != 0 || mgr.cardCount() != 1 {
						t.Fatalf("%d cards, want 1: %+v, %v", mgr.cardCount(), got, err)
					}
					return
				}
				reject := toolrejection.AsToolReject(err)
				denied := reject != nil && reject.Code == policycode.ApprovalRuleDenied ||
					got.Refusal != nil && got.Refusal.Code == policycode.ApprovalRuleDenied.String()
				if !denied || got.Stdout != "" {
					t.Fatalf("ran under a deny: %+v, %v", got, err)
				}
			})
		}
	}
}

// The answer to one command covers the program's further stages only where they
// can run nothing another rule asks about.
func TestAnAnswerDoesNotCoverACommandAnotherRuleAsksAbout(t *testing.T) {
	bin := t.TempDir()
	testutil.FailErr(t, "write the installed git", os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho installed\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const known, further, undecided = `git -P status; git -P push`, `S=status; git -P "$S"; git -P "$S" -s`, `S=status; P=push; git -P "$S"; git --new-option "$P"`
	for _, tc := range []struct {
		line  string
		rules []string
		cards int
	}{
		{known, []string{"git status", "git push"}, 2},
		{known, []string{"git status", "git *"}, 1},
		{known, []string{"git status", "command"}, 1},
		{further, []string{"git status", "git push"}, 1},
		{further, []string{"git status", "git *"}, 1},
		{further, []string{"git status", "command"}, 1},
		{undecided, []string{"git status", "git push"}, 2},
		{undecided, []string{"git *"}, 1},
	} {
		line, cards := tc.line, tc.cards
		t.Run(strings.Join(tc.rules, ",")+"/"+line, func(t *testing.T) {
			var rules []settings.ApprovalRule
			for _, pattern := range tc.rules {
				rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: pattern, Effect: settings.ApprovalEffectAsk})
			}
			af, mgr := newPipelineApprovalFixtureWith(t, rules, nil)
			mgr.once = true
			out, err := af.Invoke(t, t.Context(), "command", map[string]any{"command": line}, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
				return af.Runtime.Executor.Invoke(ctx, "command", args, call)
			})
			testutil.FailErr(t, "run "+line, err)
			if got := decodeOutcome(t, out); got.Status != 0 || mgr.cardCount() != cards {
				t.Fatalf("%d cards, want %d: %+v, %s", mgr.cardCount(), cards, got, cardTitles(mgr))
			}
		})
	}
}

// An answer about the whole command holds for the records its stages write. A
// rule about the record's own tool asks for the write.
func TestWholeCommandAnswerHoldsForRecordWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		rules []string
		cards int
	}{
		"whole command":           {[]string{"command"}, 1},
		"every tool":              {[]string{"*"}, 1},
		"write":                   {[]string{"task"}, 1},
		"whole command and write": {[]string{"command", "task"}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			var rules []settings.ApprovalRule
			for _, pattern := range tc.rules {
				rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: pattern, Effect: settings.ApprovalEffectAsk})
			}
			af, mgr := newPipelineApprovalFixtureWith(t, rules, []string{"task"})
			mgr.once = true
			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
				ID: "fixture", Tools: map[string]bool{"command": true, "read": true, "task": true}, CommandEffects: toolcontract.AllCommandEffects(),
				RecordWriteOperations: recordcommitstest.Operations(),
			}})
			bench := recordcommitstest.New(t, af.Session)
			bench.Open()
			af.Runtime.Executor.Records.SetWrites(toolexecution.RecordWrites{
				Store: bench.Store, Profiles: boundary,
				Relations: recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
					op := &specs[recordrelations.SharedFindings].Operations[0]
					op.ReleasedTools = []string{"task"}
					op.Approval = recordrelations.RowApproval{Tier: recordrelations.TierReversible, Title: "Save a finding", Text: "{summary}"}
				}),
				Rules:   recordcommitstest.NoRules,
				Current: func(_ context.Context, call tools.ToolContext) (tools.ToolContext, error) { return call, nil },
			})
			inner := af.Runtime.Owners
			af.Runtime.Owners = func(call tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				owners, err := inner(call, paths, mem, spill)
				if err != nil {
					return owners, err
				}
				op := owners.Natives["cat"]
				prepare := op.Prepare
				op.Prepare = func(ctx context.Context, p *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
					prepared, err := prepare(ctx, p, d, req)
					prepared.Invoke = func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
						// The program's own context writes, as its database commands do.
						writes := bench.Store.Begin(af.Session, call.Identity.ToolCallID, af.Session)
						proposal, err := writes.Propose(ctx, "row", []recordrelations.WriteRequest{{
							Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Operation: "shared_findings.insert", Op: recordrelations.RequestInsert,
							Columns: []string{"summary"}, Values: map[string]any{"finding_id": "row", "summary": "row"}, ID: "row", Settles: recordrelations.SettleCommit,
						}}, call.Host.RecordRequests.Admission())
						if err == nil {
							_, err = writes.Commit(ctx, proposal)
						}
						if err != nil {
							t.Logf("write the row: %v", err)
							return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
						}
						return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
					}
					return prepared, err
				}
				owners.Natives["cat"] = op
				return owners, nil
			}
			testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(af.Dir, "a.txt"), []byte("text\n"), 0o600))
			out, err := af.Invoke(t, t.Context(), "command", map[string]any{"command": "cat a.txt"}, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
				return af.Runtime.Executor.Invoke(ctx, "command", args, call)
			})
			testutil.FailErr(t, "run the command", err)
			if got := decodeOutcome(t, out); got.Status != 0 || len(bench.Effects(recordcommitstest.Findings, "row")) != 1 {
				t.Fatalf("the row was not written: %+v", got)
			}
			if got := mgr.cardCount(); got != tc.cards {
				t.Errorf("cards = %d, want %d: %s", got, tc.cards, cardTitles(mgr))
			}
		})
	}
}

// Allowing a command once to run outside the sandbox covers the files its
// stages change in that call. The next call asks again. sed runs with what the
// call was allowed; rm never does and cannot show this.
func TestOneTimeExecutionAnswerHoldsForFileChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		line  string
		cards int
	}{
		"one change":      {"sed -i s/t/u/ b.txt", 1},
		"several changes": {"sed -i s/t/u/ a.txt; sed -i s/t/u/ b.txt; cd sub; sed -i s/t/u/ b.txt", 1},
		"found by a loop": {`for f in *.txt; do sed -i s/t/u/ "$f"; done`, 1},
		"policy file":     {"sed -i s/t/u/ b.txt; sed -i s/t/u/ AGENTS.md", 2},
	} {
		t.Run(name, func(t *testing.T) {
			af, mgr := newPipelineApprovalFixture(t)
			mgr.once = true
			reviewChanges(af, "sed", false)
			testutil.FailErr(t, "make sub", os.Mkdir(filepath.Join(af.Dir, "sub"), 0o700))
			for _, file := range []string{"a.txt", "b.txt", "sub/b.txt", "AGENTS.md"} {
				testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(af.Dir, file), []byte("text\n"), 0o600))
			}
			for call := 1; call <= 2; call++ {
				args := map[string]any{"command": tc.line, "capability_request": map[string]any{"host_execution": true}}
				out, err := af.Invoke(t, t.Context(), "command", args, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
					return af.Runtime.Executor.Invoke(ctx, "command", args, call)
				})
				testutil.FailErr(t, "run "+tc.line, err)
				if got := decodeOutcome(t, out); got.Status != 0 {
					t.Fatalf("%s = %+v", tc.line, got)
				}
				if got := mgr.cardCount(); got != call*tc.cards {
					t.Fatalf("call %d: cards = %d, want %d: %s", call, got, call*tc.cards, cardTitles(mgr))
				}
				if kind := mgr.plans[len(mgr.plans)-1].Subject.Kind; (kind == hitl.ApprovalSubjectHostExecution) != (tc.cards == 1) {
					t.Fatalf("call %d: the last card asks about %s: %s", call, kind, cardTitles(mgr))
				}
			}
		})
	}
}
