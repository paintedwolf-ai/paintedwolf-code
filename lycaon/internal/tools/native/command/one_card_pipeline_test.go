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

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type pipelineCheckpointMgr struct {
	mu          sync.Mutex
	plans       []*hitl.ApprovalPlan
	requests    []hitl.CheckpointRequest
	gate        *settings.RuleApprovalGate
	directIP    *approvalstate.DirectIPCapabilityRuntime
	writeRootRT *approvalstate.SandboxPathGrantRuntime
	readPathRT  *approvalstate.SandboxPathGrantRuntime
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

func (m *pipelineCheckpointMgr) WaitForDecision(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
				if delta.Grant.Predicate.Path != nil {
					p := delta.Grant.Predicate.Path
					if p.Access == pathgrant.AccessWrite && m.writeRootRT != nil {
						m.writeRootRT.GrantChat(delta.Grant.ChatSessionID, delta.Grant.ProjectID, p.Path)
					} else if p.Access == pathgrant.AccessRead && m.readPathRT != nil {
						m.readPathRT.GrantChat(delta.Grant.ChatSessionID, delta.Grant.ProjectID, p.Path)
					}
				}
			}
		case hitl.AuthorityDirectIPPermit:
			if m.directIP != nil && delta.DirectIP != nil {
				m.directIP.IssuePermit(delta.DirectIP.PermitIdentity, delta.DirectIP.ActionDigest, delta.DirectIP.RequestDigest, delta.DirectIP.ConfinementDigest)
			}
		case hitl.AuthorityDirectIPChat:
			if m.directIP != nil && delta.DirectIP != nil {
				m.directIP.GrantChat(delta.DirectIP.ChatSessionID)
				if delta.DirectIP.ActionDigest != "" {
					m.directIP.IssuePermit(delta.DirectIP.PermitIdentity, delta.DirectIP.ActionDigest, delta.DirectIP.RequestDigest, delta.DirectIP.ConfinementDigest)
				}
			}
		case hitl.AuthorityWriteRootChat:
			if m.writeRootRT != nil {
				for _, root := range delta.WriteRoots {
					m.writeRootRT.GrantChat(req.SessionID, req.ProjectID, root)
				}
			}
		case hitl.AuthorityReadPathChat:
			if m.readPathRT != nil {
				for _, path := range delta.ReadPaths {
					m.readPathRT.GrantChat(req.SessionID, req.ProjectID, path)
				}
			}
		}
	}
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
func (m *pipelineCheckpointMgr) GetCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *pipelineCheckpointMgr) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (m *pipelineCheckpointMgr) cardCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.plans)
}

func newPipelineApprovalFixture(t *testing.T) (*askComposedFixture, *pipelineCheckpointMgr, *[]tools.ToolContext) {
	t.Helper()
	admissiontest.Enable(t)
	af := newAskComposedFixture(t)
	af.askMode = false
	af.sessionMode = api.SessionModeAgent

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	allowedTools := map[string]bool{
		"command": true, "verify": true, "read": true, "write": true, "http_request": true,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: "fixture", Tools: allowedTools, CommandEffects: toolcontract.AllCommandEffects(),
	}})
	af.Boundary, af.Runtime.Boundary = boundary, boundary
	exec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate),
		af.Runtime.Registry,
		"fixture",
	)
	exec.RegisterProgramEntry("command", nil)

	directIPRT := approvalstate.NewDirectIPCapabilityRuntime()
	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	readPathRT := approvalstate.NewSandboxPathGrantRuntime()
	mgr := &pipelineCheckpointMgr{
		gate:        approvalGate,
		directIP:    directIPRT,
		writeRootRT: writeRootRT,
		readPathRT:  readPathRT,
	}
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
	exec.Capabilities.SetDirectIPCapabilityRuntime(directIPRT)
	exec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureStrict })

	writeBroker := &session.WriteRootCheckpointBroker{
		Checkpoints: mgr,
		Runtime:     writeRootRT,
		Authority:   approvalGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	readBroker := &session.ReadPathCheckpointBroker{
		Checkpoints: mgr,
		Runtime:     readPathRT,
		Authority:   approvalGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	exec.Boundary.SetSessionWriteRootOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return writeRootRT.SessionWriteRoots(chat, af.ProjectID)
	})
	exec.Boundary.SetSessionReadOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return readPathRT.SessionWriteRoots(chat, af.ProjectID)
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
		res, err := readBroker.Authorize(ctx, command.SandboxReadPathAsk{
			SessionID:       tc.Identity.SessionID,
			ParentSessionID: tc.Identity.ParentSessionID,
			ProjectID:       tc.Identity.ProjectID,
			ToolCallID:      tc.Identity.ToolCallID,
			ProjectDir:      tc.ActiveRootPath(),
			ToolName:        tool,
			Command:         fmt.Sprintf("%v", args["command"]),
			ProposedPath:    proposed,
		})
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{Authorized: res.Authorized, DenialCause: res.DenialCause}, nil
	})
	af.Runtime.Executor = exec

	// Add native tail operation alongside cat so `swift build 2>&1 | tail -n 30`
	// runs both an external command step and a native read step.
	origOwners := af.Runtime.Owners
	af.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := origOwners(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		owners.Natives["tail"] = tailPipeOperation()
		return owners, nil
	}

	var observedMu sync.Mutex
	var observedTCs []tools.ToolContext
	af.Runtime.Launch = func(_ context.Context, plan lycexec.LaunchPlan, tc tools.ToolContext, _ io.Reader, stdout, _ io.Writer) (lycexec.LaunchResult, error) {
		observedMu.Lock()
		observedTCs = append(observedTCs, tc)
		observedMu.Unlock()
		_, _ = fmt.Fprintf(stdout, "ran %s\n", strings.Join(plan.Argv, " "))
		return lycexec.LaunchResult{ExitCode: 0}, nil
	}

	return af, mgr, &observedTCs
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
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerExited, EffectCertainty: toolcontract.NoEffect}, nil
				},
			}, nil
		},
	}
}

// TestUA06SwiftBuildTailPipelineFixtureRaisesOneCard replays the dev-store
// `swift build 2>&1 | tail -n 30` call with two declared write_root folders
// (evidence.md §1.2) and verifies it raises exactly ONE card before the run
// and delivers the approved grants to the external step.
func TestUA06SwiftBuildTailPipelineFixtureRaisesOneCard(t *testing.T) {
	af, mgr, observedTCs := newPipelineApprovalFixture(t)
	swiftpmDir := filepath.Join(t.TempDir(), "swiftpm")
	tempItemsDir := filepath.Join(t.TempDir(), "TemporaryItems")
	testutil.FailErr(t, "mkdir swiftpm", os.MkdirAll(swiftpmDir, 0700))
	testutil.FailErr(t, "mkdir TemporaryItems", os.MkdirAll(tempItemsDir, 0700))

	args := map[string]any{
		"command": "swift build 2>&1 | tail -n 30",
		"capability_request": map[string]any{
			"write_root": []any{swiftpmDir, tempItemsDir},
		},
	}
	tc := af.ToolContext("call_0976b6cf")
	out, err := af.Runtime.Executor.Invoke(t.Context(), "command", args, tc)
	testutil.FailErr(t, "invoke swift build | tail fixture", err)
	if !strings.Contains(out, "ran swift build") {
		t.Fatalf("unexpected pipeline output: %q", out)
	}
	if got := mgr.cardCount(); got != 1 {
		t.Fatalf("swift build | tail fixture raised %d cards, want 1", got)
	}
	if len(mgr.plans[0].PathSubjects) != 2 {
		t.Fatalf("expected 2 path subjects on the single card, got %d", len(mgr.plans[0].PathSubjects))
	}
	if len(*observedTCs) != 1 {
		t.Fatalf("expected 1 external step launch, got %d", len(*observedTCs))
	}
	canonSwift := pathgrant.Canonical(swiftpmDir)
	canonTemp := pathgrant.Canonical(tempItemsDir)
	gotRoots := (*observedTCs)[0].Files.GrantedWriteRoots
	hasSwift, hasTemp := false, false
	for _, r := range gotRoots {
		if pathgrant.Canonical(r) == canonSwift {
			hasSwift = true
		}
		if pathgrant.Canonical(r) == canonTemp {
			hasTemp = true
		}
	}
	if !hasSwift || !hasTemp {
		t.Fatalf("external step did not receive approved write roots: got %v, want %q and %q", gotRoots, canonSwift, canonTemp)
	}
}

// TestI5PipelineDeclarationsOncePerCallProperty verifies I5 across generated
// pipelines of 2–5 steps combining declared write roots, read paths, direct
// network, known hosts, and host execution.
func TestI5PipelineDeclarationsOncePerCallProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("I5_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse I5_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))

	for iter := 0; iter < 20; iter++ {
		af, mgr, _ := newPipelineApprovalFixture(t)
		steps := 2 + rng.Intn(4) // 2 to 5 steps
		parts := make([]string, 0, steps)
		parts = append(parts, fmt.Sprintf("swift build --step-%d", iter))
		for s := 1; s < steps; s++ {
			if rng.Intn(2) == 0 {
				parts = append(parts, "tail -n 10")
			} else {
				parts = append(parts, "cat")
			}
		}
		pipelineCmd := strings.Join(parts, " | ")

		numWriteRoots := rng.Intn(3)
		numReadPaths := rng.Intn(3)
		withDirectIP := rng.Intn(2) == 1
		withKnownHost := withDirectIP && rng.Intn(2) == 1
		withHostExec := rng.Intn(2) == 1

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
			dip := map[string]any{}
			if withKnownHost {
				dip["declared_destinations"] = []any{fmt.Sprintf("pipe-%d.example.test", iter)}
			}
			capReq["direct_ip"] = dip
		}
		if withHostExec {
			capReq["host_execution"] = true
		}

		args := map[string]any{"command": pipelineCmd}
		if len(capReq) > 0 {
			args["capability_request"] = capReq
		}

		tc := af.ToolContext(fmt.Sprintf("i5-pipe-%d", iter))
		if _, err := af.Runtime.Executor.Invoke(t.Context(), "command", args, tc); err != nil {
			t.Fatalf("seed=%d iter=%d steps=%d (write=%d read=%d directIP=%v host=%v hostExec=%v): invoke error: %v",
				seed, iter, steps, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, err)
		}
		if cards := mgr.cardCount(); cards > 1 {
			t.Fatalf("I5 VIOLATION seed=%d iter=%d steps=%d (write=%d read=%d directIP=%v host=%v hostExec=%v): raised %d cards before run, want <= 1",
				seed, iter, steps, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, cards)
		}
	}
}
