package command_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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

func commandToolContext(root, sessionID, workerJobID string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID,
			WorkerJobID: workerJobID,
			Agent:       "implement"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "primary", Path: root, IsPrimary: true}}},
	}
}

// newCommandTool builds the retained confined runner used by one-shot
// captures and external process launches.
func newCommandTool(t *testing.T) (*command.CommandTool, *bgprocess.Registry) {
	t.Helper()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "implement", Tools: map[string]bool{"command": true}},
	})
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	// Command output reads are screened, so a registry without a projector withholds them.
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	return &command.CommandTool{
		Runner:     hostcmd.NewRunner(),
		Boundary:   boundary,
		Background: reg,
	}, reg
}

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
	return &hitl.CheckpointResponse{CheckpointID: id, Status: hitl.DecisionStatusPending}, nil
}

func (m *pipelineCheckpointMgr) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.decline {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       hitl.DecisionStatusRejected,
			ResolvedBy:   "human",
			Result:       &hitl.DecisionResult{Approved: false, OptionID: "deny"},
		}, nil
	}
	idx := len(m.plans) - 1
	plan := m.plans[idx]
	req := m.requests[idx]
	var chosen hitl.ApprovalOption
	found := false
	for _, opt := range plan.Options {
		if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove && opt.Rung == hitl.ApprovalRungChat {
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
		switch delta.Kind {
		case hitl.AuthorityGenericGrant:
			if m.gate != nil && delta.Grant != nil {
				_, _ = m.gate.ApplyGrant(*delta.Grant)
			}
		case hitl.AuthorityDirectIPPermit:
			if m.directIP != nil && delta.DirectIPLease != nil {
				lease := *delta.DirectIPLease
				m.directIP.IssuePermit(delta.PermitIdentity(), lease.ActionDigest, lease.RequestDigest, lease.ConfinementDigest)
			}
		case hitl.AuthorityDirectIPChat:
			if m.directIP != nil && delta.DirectIPLease != nil {
				lease := *delta.DirectIPLease
				m.directIP.GrantChat(delta.ChatSessionID, lease, "", "", nil)
				if lease.ActionDigest != "" {
					m.directIP.IssuePermit(delta.PermitIdentity(), lease.ActionDigest, lease.RequestDigest, lease.ConfinementDigest)
				}
			}
		}
	}
	_ = req
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       hitl.DecisionStatusApproved,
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
		"command": true, "verify": true, "read": true, "write": true, "http_request": true,
	}
	for _, tool := range extraTools {
		allowedTools[tool] = true
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: "fixture", Tools: allowedTools, CommandEffects: toolcontract.AllCommandEffects(),
	}})
	af.Boundary, af.Runtime.Boundary = boundary, boundary
	testutil.FailErr(t, "register command entry", af.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return af.Runtime.Run(ctx, "command", args, tc)
	}))
	exec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate),
		af.Runtime.Registry,
		"fixture",
	)
	exec.SetProgramEntry("command", nil)

	directIPRT := approvalstate.NewDirectIPCapabilityRuntime()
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
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
				},
			}, nil
		},
	}
}

// TestI5PipelineDeclarationsOncePerCallProperty verifies I5 across the fixed
// dev-store `swift build 2>&1 | tail -n 30` call (iter == 0, evidence.md §1.2)
// and generated pipelines of 2–5 steps combining declared write roots, read
// paths, direct network, known hosts, and host execution — checking both
// approval (at most one card) and decline (refused once, zero grants installed).
func TestI5PipelineDeclarationsOncePerCallProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("I5_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse I5_SEED", err)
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
			t.Fatalf("I5 VIOLATION seed=%d iter=%d steps=%d (write=%d read=%d directIP=%v host=%v hostExec=%v): raised %d cards before run, want <= 1",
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
