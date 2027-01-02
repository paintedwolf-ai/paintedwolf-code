package toolexecution_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram/commandprogramtest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	"github.com/lycaon/lycaon/pkg/api"
)

// The collaborator represents a current unresolved policy reason. Its fixed
// answer isolates whether the composition layer improperly discards that answer;
// real rule matching and persistence are tested in the companion integration test.
type unresolvedPolicyGate struct {
	countingApprovalGate
	reason api.ApprovalGate
}

func (*unresolvedPolicyGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return nil
}

func (g *unresolvedPolicyGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return &hitl.ApprovalResult{Decision: &gate.Decision{
		Primary: g.reason,
		Cited:   []gate.Fact{{Key: "fixture.uncovered", Value: "new-subject", Source: "fixture"}},
	}}, nil
}

func TestBoundaryFlagsCannotDiscardUnresolvedPolicyReasons(t *testing.T) {
	for _, reason := range []api.ApprovalGate{
		api.GateUserRule, api.GateAuthorityMisuse, api.GateIncompleteFacts,
		api.GateOutsideRootsWrite, api.GateAgentPolicyChange,
	} {
		for _, reviewed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/prior-review-%t", reason, reviewed), func(t *testing.T) {
				boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
					ID: "implement", Tools: map[string]bool{"command": true},
				}})
				engine := toolexecution.NewApprovalPolicyEngine(
					toolprofiles.NewProfilePolicyEngine(boundary), &unresolvedPolicyGate{reason: reason},
				)
				decision, err := engine.Evaluate(t.Context(), platform.PolicyContext{
					ProfileID: "implement", ToolName: "command",
					ToolArgs:                  map[string]any{"command": "printf fixture"},
					ConfineRequest:            confine.Request{HostExecution: true},
					BoundaryApprovalSatisfied: true, PolicyWritesReviewed: reviewed,
				})
				testutil.FailErr(t, "compose current unresolved reason with prior boundary flags", err)
				if decision == nil || decision.Allowed || !decision.RequiresApproval || decision.Approval == nil || decision.Approval.Decision == nil || decision.Approval.Decision.Primary != reason {
					t.Fatalf("prior boundary flags discarded unresolved %s: %+v", reason, decision)
				}
			})
		}
	}
}

// recordingCheckpointMgr records every raised checkpoint card and settles it
// immediately (approve or decline), applying the chosen option's authority
// deltas into the test's grant stores just like production resolution.
type recordingCheckpointMgr struct {
	hitl.CheckpointManager
	mu             sync.Mutex
	requests       []hitl.CheckpointRequest
	plans          []*hitl.ApprovalPlan
	decline        bool
	chooseRung     hitl.ApprovalOptionRung
	lastChosenRung hitl.ApprovalOptionRung
	gate           *settings.RuleApprovalGate
	directIP       *approvalstate.DirectIPCapabilityRuntime
	writeRootRT    *approvalstate.SandboxPathGrantRuntime
	readPathRT     *approvalstate.SandboxPathGrantRuntime
	installedDelt  []hitl.AuthorityDeltaKind
}

func (m *recordingCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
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
	if len(m.requests) >= 20 {
		return nil, fmt.Errorf("unexpected checkpoint approval loop (%d requests)", len(m.requests))
	}
	id := fmt.Sprintf("cp-%d", len(m.requests)+1)
	m.requests = append(m.requests, req)
	m.plans = append(m.plans, plan)
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       api.CheckpointStatusPending,
	}, nil
}

func (m *recordingCheckpointMgr) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := len(m.plans) - 1
	if idx < 0 {
		return nil, fmt.Errorf("missing checkpoint %s", checkpointID)
	}
	plan := m.plans[idx]
	req := m.requests[idx]
	if m.decline {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusRejected,
			ResolvedBy:   "human",
			Result:       &hitl.DecisionResult{Approved: false},
		}, nil
	}
	chosen, ok := m.pickOption(plan)
	if !ok {
		return nil, fmt.Errorf("no affirmative option in plan %s", plan.ID)
	}
	m.lastChosenRung = chosen.Rung
	if err := m.installAuthority(req, plan, chosen); err != nil {
		return nil, err
	}
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       api.CheckpointStatusApproved,
		ResolvedBy:   "human",
		Result: &hitl.DecisionResult{
			Approved: true,
			OptionID: chosen.ID,
		},
	}, nil
}

func (m *recordingCheckpointMgr) pickOption(plan *hitl.ApprovalPlan) (hitl.ApprovalOption, bool) {
	if m.chooseRung != "" {
		for _, opt := range plan.Options {
			if !opt.Disabled && opt.Kind != hitl.ApprovalOptionQuiet && opt.DecisionAction == hitl.ApprovalOptionApprove && opt.Rung == m.chooseRung {
				return opt, true
			}
		}
	}
	if opt, ok := plan.Option(plan.RecommendedOptionID); ok && !opt.Disabled && opt.Kind != hitl.ApprovalOptionQuiet {
		return opt, true
	}
	for _, opt := range plan.Options {
		if !opt.Disabled && opt.Kind != hitl.ApprovalOptionQuiet && opt.DecisionAction == hitl.ApprovalOptionApprove {
			return opt, true
		}
	}
	return hitl.ApprovalOption{}, false
}

func (m *recordingCheckpointMgr) installAuthority(_ hitl.CheckpointRequest, _ *hitl.ApprovalPlan, option hitl.ApprovalOption) error {
	for _, delta := range option.Authority {
		m.installedDelt = append(m.installedDelt, delta.Kind)
		if delta.Kind == hitl.AuthorityGrant && m.gate != nil && delta.Grant != nil {
			if _, err := m.gate.ApplyGrant(*delta.Grant); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *recordingCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}
func (m *recordingCheckpointMgr) GetCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *recordingCheckpointMgr) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (m *recordingCheckpointMgr) cardCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.plans)
}

type ua06Harness struct {
	root          string
	store         *settings.ApprovalStore
	gate          *settings.RuleApprovalGate
	mgr           *recordingCheckpointMgr
	directIPRT    *approvalstate.DirectIPCapabilityRuntime
	writeRootRT   *approvalstate.SandboxPathGrantRuntime
	readPathRT    *approvalstate.SandboxPathGrantRuntime
	registry      *tools.DefaultRegistry
	executor      *toolexecution.Executor
	readDenyPaths []string
}

// ua06HandlerTools are the entries the UA06 harness registers as handlers.
var ua06HandlerTools = []string{"command", "http_request"}

// catalogOperationRegistry offers every cataloged command operation, as the
// app does, so a program stage runs under its catalog identity. Tools the
// caller registers as handlers are left for it.
func catalogOperationRegistry(t *testing.T, handlers ...string) *tools.DefaultRegistry {
	t.Helper()
	registry := tools.NewDefaultRegistry()
	programs, err := commandprogramtest.NativePrograms()
	testutil.FailErr(t, "catalog native programs", err)
	offered := map[string]bool{}
	for _, p := range programs {
		if p.Tool == "" || offered[p.Tool] || slices.Contains(handlers, p.Tool) || !toolcontract.IsCommandOperation(p.Tool) {
			continue
		}
		offered[p.Tool] = true
		testutil.FailErr(t, "offer "+p.Tool, registry.RegisterOperation(p.Tool))
	}
	return registry
}

func newUA06Harness(t *testing.T, rules []settings.ApprovalRule) *ua06Harness {
	t.Helper()
	admissiontest.Enable(t)
	root := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	if len(rules) > 0 {
		testutil.FailErr(t, "save rules", store.PutProject(root, settings.ApprovalConfig{Rules: rules}))
	}
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	ua06Tools := map[string]bool{
		"command":      true,
		"http_request": true,
		"read":         true,
	}
	if catalogProgs, cErr := commandprogramtest.NativePrograms(); cErr == nil {
		for _, p := range catalogProgs {
			if p.Tool != "" {
				ua06Tools[p.Tool] = true
			}
		}
	}
	allEffects, err := toolcontract.NewCommandEffects(
		toolcontract.CommandReadOnly,
		toolcontract.CommandMutation,
		toolcontract.CommandExternalExec,
	)
	testutil.FailErr(t, "compile command effects", err)
	profiles := append(fixtureToolProfiles(t), sandbox.ToolProfile{
		ID:             "ua06",
		Tools:          ua06Tools,
		CommandEffects: allEffects,
	})
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), profiles)
	registry := catalogOperationRegistry(t, ua06HandlerTools...)
	executor := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate),
		registry,
		"ua06",
	)
	directIPRT := approvalstate.NewDirectIPCapabilityRuntime(approvalGate)
	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRootRT.SetPathGrantsSource(approvalGate.PathGrants, pathgrant.AccessWrite)
	readPathRT := approvalstate.NewSandboxPathGrantRuntime()
	readPathRT.SetPathGrantsSource(approvalGate.PathGrants, pathgrant.AccessRead)
	mgr := &recordingCheckpointMgr{
		gate:        approvalGate,
		directIP:    directIPRT,
		writeRootRT: writeRootRT,
		readPathRT:  readPathRT,
	}
	executor.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
	executor.Capabilities.SetDirectIPCapabilityRuntime(directIPRT)
	executor.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureStrict })
	executor.Secrets.SetSecretExposureSource(func(context.Context, string) (bool, error) { return false, nil })

	writeBroker := &session.WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: mgr,
		Runtime:     writeRootRT,
		ReadRuntime: readPathRT,
		Authority:   approvalGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	executor.Boundary.SetSessionWriteRootOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return writeRootRT.SessionWriteRoots(chat, "proj-ua06")
	})
	executor.Boundary.SetSessionReadPathOverlay(func(_ context.Context, sessID, parentID string) []string {
		chat := sessID
		if parentID != "" {
			chat = parentID
		}
		return readPathRT.SessionWriteRoots(chat, "proj-ua06")
	})
	executor.Boundary.SetWriteRootPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, proposed string) (toolexecution.PathPreflightResult, error) {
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
		return toolexecution.PathPreflightResult{
			Authorized:         res.Authorized,
			DenialCause:        res.DenialCause,
			ApprovalResolvedBy: res.ApprovalResolvedBy,
			UserGuidance:       res.UserGuidance,
		}, nil
	})
	h := &ua06Harness{
		root:        root,
		store:       store,
		gate:        approvalGate,
		mgr:         mgr,
		directIPRT:  directIPRT,
		writeRootRT: writeRootRT,
		readPathRT:  readPathRT,
		registry:    registry,
		executor:    executor,
	}
	executor.Boundary.SetReadPathPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, proposed string) (toolexecution.PathPreflightResult, error) {
		res, err := writeBroker.AuthorizeRead(ctx, command.SandboxReadPathAsk{
			SessionID:        tc.Identity.SessionID,
			ParentSessionID:  tc.Identity.ParentSessionID,
			ProjectID:        tc.Identity.ProjectID,
			ToolCallID:       tc.Identity.ToolCallID,
			ProjectDir:       tc.ActiveRootPath(),
			ToolName:         tool,
			Command:          fmt.Sprintf("%v", args["command"]),
			ProposedReadPath: proposed,
			ReadDenyPaths:    h.readDenyPaths,
		})
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{
			Authorized:         res.Authorized,
			DenialCause:        res.DenialCause,
			ApprovalResolvedBy: res.ApprovalResolvedBy,
			UserGuidance:       res.UserGuidance,
		}, nil
	})
	return h
}

func (h *ua06Harness) toolContext(callID string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-ua06",
			ProjectID:  "proj-ua06",
			ToolCallID: callID,
			Agent:      "ua06",
		},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: h.root, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}
}

// TestDeclaredCapabilitiesRaiseOneCardPerCall verifies the systemic invariant
// ("One tool call raises at most one card before it runs") across the fixed
// dev-store curl call (iter == 0) and randomized
// combinations of write roots, read paths, direct network, known hosts,
// package installs, host execution, and tool policy asks — checking approve
// (grant installation and zero in-run cards on pre-approved hops), decline
// (refused once with zero grants installed), and outright policy refusal
// (zero cards raised).
//
//nolint:funlen // One randomized property over every card a call can raise.
func TestDeclaredCapabilitiesRaiseOneCardPerCall(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("ONE_CARD_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse ONE_CARD_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))
	catalogPrograms, err := commandprogramtest.NativePrograms()
	testutil.FailErr(t, "NativePrograms", err)
	if len(catalogPrograms) == 0 {
		t.Fatal("NativePrograms returned no cataloged native programs")
	}

	for iter := 0; iter < 32; iter++ {
		var (
			withToolPolicy   bool
			isHTTP           bool
			numWriteRoots    int
			numReadPaths     int
			withDirectIP     bool
			withKnownHost    bool
			withHostExec     bool
			withPkgInstall   bool
			chooseRung       hitl.ApprovalOptionRung
			toolName         string
			loweredTool      string
			policyIdentities []string
			args             map[string]any
			inRunHopURLs     []string
			readDenyPaths    []string
			writeRoots       []string
		)

		switch iter {
		case 0:
			// Fixed first draw: the dev-store curl call.
			withToolPolicy = true
			isHTTP = true
			withDirectIP = true
			withKnownHost = true
			chooseRung = hitl.ApprovalRungOnce
			toolName = "http_request"
			policyIdentities = []string{"http_request"}
			gutenbergRaw := "https://www.gutenberg.org/files/1342/1342-0.txt"
			inRunHopURLs = []string{gutenbergRaw}
			args = map[string]any{
				"url":    gutenbergRaw,
				"method": "GET",
				"capability_request": map[string]any{
					"direct_ip": map[string]any{
						"declared_destinations": []any{"www.gutenberg.org"},
					},
				},
			}
		case 1:
			// Fixed second draw: two write roots, two read paths, chat rung, and top-level command ask.
			withToolPolicy = true
			isHTTP = false
			numWriteRoots = 2
			numReadPaths = 2
			withDirectIP = false
			withKnownHost = false
			withHostExec = false
			withPkgInstall = false
			chooseRung = hitl.ApprovalRungChat
			toolName = "command"
			policyIdentities = []string{"command"}
			args = map[string]any{"command": "echo two-roots-check"}
			roots := make([]any, 0, numWriteRoots)
			for i := 0; i < numWriteRoots; i++ {
				dir := filepath.Join(t.TempDir(), fmt.Sprintf("w-det-%d", i))
				testutil.FailErr(t, "mkdir deterministic write root", os.MkdirAll(dir, 0700))
				roots = append(roots, dir)
				writeRoots = append(writeRoots, dir)
			}
			paths := make([]any, 0, numReadPaths)
			for i := 0; i < numReadPaths; i++ {
				file := filepath.Join(t.TempDir(), fmt.Sprintf("r-det-%d.txt", i))
				testutil.FailErr(t, "write deterministic read file", os.WriteFile(file, []byte("x"), 0600))
				paths = append(paths, file)
				readDenyPaths = append(readDenyPaths, file)
			}
			args["capability_request"] = map[string]any{
				"write_root": roots,
				"read_path":  paths,
			}
		default:
			withToolPolicy = rng.Intn(2) == 1
			isHTTP = rng.Intn(2) == 1
			numWriteRoots = rng.Intn(3)
			numReadPaths = rng.Intn(3)
			withDirectIP = rng.Intn(2) == 1
			withKnownHost = rng.Intn(2) == 1
			withHostExec = !isHTTP && rng.Intn(2) == 1
			withPkgInstall = !isHTTP && !withDirectIP && !withHostExec && rng.Intn(3) == 0
			if rng.Intn(2) == 0 {
				chooseRung = hitl.ApprovalRungChat
			} else {
				chooseRung = hitl.ApprovalRungOnce
			}
			toolName = "command"
			if isHTTP {
				toolName = "http_request"
			}
			policyIdentities = []string{toolName}

			host := fmt.Sprintf("host-%d.example.test", iter)
			urlForms := []string{
				fmt.Sprintf("https://%s/resource", host),
				fmt.Sprintf("http://%s/resource", host),
				fmt.Sprintf("https://%s:8443/resource", host),
			}
			declaredForms := []string{
				host,
				fmt.Sprintf("%s:8443", host),
				fmt.Sprintf("https://%s/resource", host),
				fmt.Sprintf("http://%s/resource", host),
			}
			selectedURL := urlForms[rng.Intn(len(urlForms))]
			selectedDeclared := declaredForms[rng.Intn(len(declaredForms))]
			if isHTTP {
				if withKnownHost {
					inRunHopURLs = append(inRunHopURLs, selectedURL)
				}
				if withDirectIP && withKnownHost {
					if strings.Contains(selectedDeclared, "://") {
						inRunHopURLs = append(inRunHopURLs, selectedDeclared)
					} else {
						inRunHopURLs = append(inRunHopURLs, "https://"+selectedDeclared+"/declared")
					}
				}
			}

			args = map[string]any{}
			if isHTTP {
				if withKnownHost {
					args["url"] = selectedURL
				} else {
					args["url"] = "https://example.test/default"
				}
				args["method"] = "GET"
			} else if withPkgInstall {
				args["command"] = "uv pip install pytest==9.2.0"
			} else {
				prog := catalogPrograms[rng.Intn(len(catalogPrograms))]
				inner := fmt.Sprintf("%s iter-%d", prog.Command, iter)
				switch rng.Intn(8) {
				case 0:
					args["command"] = inner
				case 1:
					args["command"] = "echo ok | " + inner
				case 2:
					args["command"] = "true && " + inner
				case 3:
					args["command"] = "( " + inner + " )"
				case 4:
					args["command"] = fmt.Sprintf(`echo "$(%s)"`, inner)
				case 5:
					args["command"] = fmt.Sprintf("if true; then %s; fi", inner)
				case 6:
					args["command"] = fmt.Sprintf("for _ in 1; do %s; done", inner)
				default:
					args["command"] = fmt.Sprintf("f() { %s; }; f", inner)
				}
				// The stage runs as the identity the harness registry admits.
				loweredTool = catalogOperationRegistry(t, ua06HandlerTools...).ProgramStageTool(prog.Tool, prog.Command)
				if loweredTool != "" && loweredTool != toolName {
					policyIdentities = append(policyIdentities, loweredTool)
				}
			}

			capReq := map[string]any{}
			if !isHTTP && numWriteRoots > 0 {
				roots := make([]any, 0, numWriteRoots)
				for i := 0; i < numWriteRoots; i++ {
					dir := filepath.Join(t.TempDir(), fmt.Sprintf("w-%d-%d", iter, i))
					testutil.FailErr(t, "mkdir write root", os.MkdirAll(dir, 0700))
					roots = append(roots, dir)
					writeRoots = append(writeRoots, dir)
				}
				capReq["write_root"] = roots
			}
			if !isHTTP && numReadPaths > 0 {
				paths := make([]any, 0, numReadPaths)
				for i := 0; i < numReadPaths; i++ {
					file := filepath.Join(t.TempDir(), fmt.Sprintf("r-%d-%d.txt", iter, i))
					testutil.FailErr(t, "write read file", os.WriteFile(file, []byte("x"), 0600))
					paths = append(paths, file)
					readDenyPaths = append(readDenyPaths, file)
				}
				capReq["read_path"] = paths
			}
			if withDirectIP {
				dip := map[string]any{}
				if withKnownHost {
					dip["declared_destinations"] = []any{selectedDeclared}
				}
				capReq["direct_ip"] = dip
			}
			if withHostExec {
				capReq["host_execution"] = true
			}
			if len(capReq) > 0 {
				args["capability_request"] = capReq
			}
		}

		var rules []settings.ApprovalRule
		if withToolPolicy {
			if len(policyIdentities) > 1 && rng.Intn(3) == 0 {
				// Ask on every tool identity the call runs as.
				for _, id := range policyIdentities {
					rules = append(rules, settings.ApprovalRule{
						Category: settings.ApprovalCategoryTool,
						Pattern:  id,
						Effect:   settings.ApprovalEffectAsk,
					})
				}
			} else {
				targetIdentity := policyIdentities[rng.Intn(len(policyIdentities))]
				rules = append(rules, settings.ApprovalRule{
					Category: settings.ApprovalCategoryTool,
					Pattern:  targetIdentity,
					Effect:   settings.ApprovalEffectAsk,
				})
			}
		}

		// 1. Approve path: at most 1 card, handler runs, pre-approved hops
		// raise 0 cards, and chat-rung approvals install path grants. Reached
		// stages run through the real dispatcher in the command package's
		// TestLoweredToolPolicyRaisesOneCardPerCall.
		h := newUA06Harness(t, rules)
		h.readDenyPaths = readDenyPaths
		h.mgr.chooseRung = chooseRung
		handlerRan := false
		testutil.FailErr(t, "register "+toolName, h.registry.Register(toolName, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			handlerRan = true
			if withDirectIP && !withHostExec && !tc.Direct.DirectIPAuthorized {
				return "", fmt.Errorf("expected direct_ip authorized on handler")
			}
			if len(inRunHopURLs) > 0 {
				hopCtx := egressgate.WithReviewedRecipients(ctx)
				hopCtx = egressgate.WithAttribution(hopCtx, tools.HTTPRequestEgressAttribution(tc))
				defer confine.ForgetEgressAction(tc.Identity.SessionID, tc.EffectActionID())
				for _, hopRaw := range inRunHopURLs {
					hopURL, parseErr := url.Parse(hopRaw)
					if parseErr != nil {
						return "", parseErr
					}
					if hopErr := egressgate.AwaitHTTPHop(hopCtx, hopURL, "GET", ""); hopErr != nil {
						return "", hopErr
					}
				}
			}
			return "ok", nil
		}))

		out, err := h.executor.Invoke(t.Context(), toolName, args, h.toolContext(fmt.Sprintf("i5-call-%d", iter)))
		if err != nil {
			t.Fatalf("seed=%d iter=%d tool=%s (write=%d read=%d directIP=%v host=%v hostExec=%v pkg=%v policy=%v): invoke error: %v",
				seed, iter, toolName, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, withPkgInstall, withToolPolicy, err)
		}
		if out != "ok" || !handlerRan {
			t.Fatalf("seed=%d iter=%d: handler out=%q ran=%v, want ok/true", seed, iter, out, handlerRan)
		}
		cards := h.mgr.cardCount()
		if cards > 1 {
			t.Fatalf("one-card violation seed=%d iter=%d tool=%s (write=%d read=%d directIP=%v host=%v hostExec=%v pkg=%v policy=%v): raised %d cards before run, want <= 1",
				seed, iter, toolName, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, withPkgInstall, withToolPolicy, cards)
		}
		hasTopLevelAsk := slices.ContainsFunc(rules, func(r settings.ApprovalRule) bool {
			return r.Category == settings.ApprovalCategoryTool && r.Pattern == toolName && r.Effect == settings.ApprovalEffectAsk
		})
		if (iter == 1 || hasTopLevelAsk) && cards != 1 {
			t.Fatalf("seed=%d iter=%d tool=%s: explicit top-level ask raised %d cards, want 1", seed, iter, toolName, cards)
		}
		if h.mgr.lastChosenRung == hitl.ApprovalRungChat && !isHTTP && !withHostExec {
			gotPathGrants := h.gate.PathGrants("sess-ua06", "proj-ua06")
			if len(writeRoots) > 0 {
				gotWriteRoots := h.writeRootRT.SessionWriteRoots("sess-ua06", "proj-ua06")
				for _, wantRoot := range writeRoots {
					canon := pathgrant.Canonical(wantRoot)
					if !slices.Contains(gotWriteRoots, canon) {
						t.Fatalf("seed=%d iter=%d: write_root %q missing from SessionWriteRoots %v", seed, iter, canon, gotWriteRoots)
					}
					if !slices.ContainsFunc(gotPathGrants, func(p pathgrant.Path) bool {
						return p.Path == canon && p.Access == pathgrant.AccessWrite
					}) {
						t.Fatalf("seed=%d iter=%d: write_root %q (access=write) missing from PathGrants %+v", seed, iter, canon, gotPathGrants)
					}
				}
			}
			if len(readDenyPaths) > 0 {
				gotReadPaths := h.readPathRT.SessionWriteRoots("sess-ua06", "proj-ua06")
				for _, wantPath := range readDenyPaths {
					canon := pathgrant.Canonical(wantPath)
					if !slices.Contains(gotReadPaths, canon) {
						t.Fatalf("seed=%d iter=%d: read_path %q missing from SessionWriteRoots %v", seed, iter, canon, gotReadPaths)
					}
					if !slices.ContainsFunc(gotPathGrants, func(p pathgrant.Path) bool {
						return p.Path == canon && p.Access == pathgrant.AccessRead
					}) {
						t.Fatalf("seed=%d iter=%d: read_path %q (access=read) missing from PathGrants %+v", seed, iter, canon, gotPathGrants)
					}
				}
			}
			if len(writeRoots) > 0 || len(readDenyPaths) > 0 {
				if leaked := h.gate.PathGrants("other-sess", "proj-ua06"); len(leaked) != 0 {
					t.Fatalf("seed=%d iter=%d: chat path grants leaked to other session: %+v", seed, iter, leaked)
				}
				if leaked := h.gate.PathGrants("sess-ua06", "other-proj"); len(leaked) != 0 {
					t.Fatalf("seed=%d iter=%d: chat path grants leaked to other project: %+v", seed, iter, leaked)
				}
			}
		}
		if iter == 0 {
			if cards != 1 {
				t.Fatalf("dev-store curl draw raised %d cards, want 1", cards)
			}
			plan := h.mgr.plans[0]
			if plan.Subject.Kind != hitl.ApprovalSubjectActionSet {
				t.Fatalf("composed curl subject kind = %q, want %q", plan.Subject.Kind, hitl.ApprovalSubjectActionSet)
			}
			var targetKinds []string
			var destLabels []string
			for _, tgt := range plan.Subject.Targets {
				targetKinds = append(targetKinds, string(tgt.Kind))
				if tgt.Kind == api.ApprovalTargetKindDestination {
					destLabels = append(destLabels, tgt.Label)
				}
			}
			if !slices.Contains(targetKinds, "direct_ip") || !slices.Contains(destLabels, "www.gutenberg.org") || len(plan.Subject.Targets) < 3 {
				t.Fatalf("composed curl plan missing expected targets (want direct_ip + destination:www.gutenberg.org + action): %+v", plan.Subject.Targets)
			}
			// Redirect to another origin still asks from egressgate.
			redirectURL, parseErr := url.Parse("https://other-origin.example/redirect.txt")
			testutil.FailErr(t, "parse redirect url", parseErr)
			rCtx := egressgate.WithReviewedRecipients(t.Context())
			rCtx = egressgate.WithAttribution(rCtx, confine.EgressCommand{
				SessionID: "sess-ua06", RootSessionID: "sess-ua06", ProjectID: "proj-ua06",
				ProjectDir: h.root, ToolCallID: "call_redirect", Image: "http_request",
				ToolName: "http_request", ActionID: "act_redirect",
			})
			t.Cleanup(func() { confine.ForgetEgressAction("sess-ua06", "act_redirect") })
			egressgate.ApproveRecipient(rCtx, "https://www.gutenberg.org")
			beforeRedirect := h.mgr.cardCount()
			testutil.FailErr(t, "redirect hop", egressgate.AwaitHTTPHop(rCtx, redirectURL, "GET", ""))
			if h.mgr.cardCount() != beforeRedirect+1 {
				t.Fatalf("redirect to another origin raised %d cards, want 1", h.mgr.cardCount()-beforeRedirect)
			}
		}

		// 2. Decline path: whenever a card was raised, declining refuses once,
		// never runs the handler, and installs zero grants.
		if cards == 1 {
			hDecline := newUA06Harness(t, rules)
			hDecline.readDenyPaths = readDenyPaths
			hDecline.mgr.decline = true
			declineRan := false
			testutil.FailErr(t, "register "+toolName, hDecline.registry.Register(toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				declineRan = true
				return "ok", nil
			}))
			if _, declineErr := hDecline.executor.Invoke(t.Context(), toolName, args, hDecline.toolContext(fmt.Sprintf("i5-decline-%d", iter))); declineErr == nil {
				t.Fatalf("seed=%d iter=%d: declined call succeeded", seed, iter)
			}
			if declineRan {
				t.Fatalf("seed=%d iter=%d: declined call ran handler", seed, iter)
			}
			if got := hDecline.mgr.cardCount(); got != 1 {
				t.Fatalf("seed=%d iter=%d: declined call raised %d cards, want 1", seed, iter, got)
			}
			if len(hDecline.writeRootRT.SessionWriteRoots("sess-ua06", "proj-ua06")) != 0 {
				t.Fatalf("seed=%d iter=%d: declined call installed write_root grant", seed, iter)
			}
			if len(hDecline.readPathRT.SessionWriteRoots("sess-ua06", "proj-ua06")) != 0 {
				t.Fatalf("seed=%d iter=%d: declined call installed read_path grant", seed, iter)
			}
		}

		// 3. Outright policy refusal (D10): refuses before anything is asked (0 cards),
		// ranging over every tool identity the call runs as (called tool and lowered native tool).
		if iter%4 == 0 || (loweredTool != "" && iter%2 == 1) {
			denyIdentity := policyIdentities[rng.Intn(len(policyIdentities))]
			hDeny := newUA06Harness(t, []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: denyIdentity, Effect: settings.ApprovalEffectDeny},
			})
			hDeny.readDenyPaths = readDenyPaths
			testutil.FailErr(t, "register "+toolName, hDeny.registry.Register(toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				t.Fatalf("seed=%d iter=%d denyIdentity=%s: denied call ran handler", seed, iter, denyIdentity)
				return "", nil
			}))
			if _, denyErr := hDeny.executor.Invoke(t.Context(), toolName, args, hDeny.toolContext(fmt.Sprintf("i5-deny-%d", iter))); denyErr == nil {
				t.Fatalf("seed=%d iter=%d denyIdentity=%s: denied call succeeded", seed, iter, denyIdentity)
			}
			if got := hDeny.mgr.cardCount(); got != 0 {
				t.Fatalf("seed=%d iter=%d denyIdentity=%s: outright policy deny raised %d cards before refusing, want 0", seed, iter, denyIdentity, got)
			}
		}
	}
}

// The real gate owns reviewed-reason coverage; the supplied detection is a
// structured producer fact, not a simulated gate verdict or an OS-boundary claim.
type reviewDetectionSource struct{ matches []hitl.DetectionMatch }

func (s reviewDetectionSource) ActionMatches(action hitl.ProposedAction, _ gate.Posture) []hitl.ActionDetection {
	var out []hitl.ActionDetection
	for _, match := range s.matches {
		detection := hitl.ActionDetection{DetectionMatch: match}
		for i := range action.Invocation.Files {
			detection.Files = append(detection.Files, i)
		}
		out = append(out, detection)
	}
	return out
}

// An approval holds for the rules and the files it named. The severity of a rule
// it named never decides whether another one is asked.
func TestAnAnsweredRuleNeverHidesAnother(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "name the project", err)
	rule := func(id, level string) hitl.DetectionMatch {
		return hitl.DetectionMatch{PackID: "fixture", RuleID: id, RuleTitle: id, Level: level, Local: true, Tagged: true}
	}
	severe, equal, mild := rule("severe", "critical"), rule("equal", "critical"), rule("mild", "high")
	first := hitl.NativePathTarget{Path: filepath.Join(root, "first"), Write: true}
	second := hitl.NativePathTarget{Path: filepath.Join(root, "second"), Write: true}
	for _, name := range []string{"folder/below", "beside"} {
		testutil.FailErr(t, "make a folder", os.MkdirAll(filepath.Join(root, name), 0o755))
	}
	testutil.FailErr(t, "link out of the folder", os.Symlink(filepath.Join(root, "beside"), filepath.Join(root, "folder/out")))
	folder := hitl.NativePathTarget{Path: filepath.Join(root, "folder"), Change: hitl.FileRemoval}
	in := func(name string, change hitl.FileChangeKind) hitl.NativePathTarget {
		path := filepath.Join(root, name)
		if os.MkdirAll(filepath.Dir(path), 0o755) != nil || os.WriteFile(path, []byte("text"), 0o600) != nil {
			t.Fatalf("write %s", name)
		}
		return hitl.NativePathTarget{Path: path, Change: change}
	}
	type step struct {
		rules []hitl.DetectionMatch
		files []hitl.NativePathTarget
	}
	for _, tc := range []struct {
		name            string
		approved, later step
		asks            bool
		// between happens after the answer.
		between func() error
	}{
		{"same rule and file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, false, nil},
		{"milder rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, true, nil},
		{"equal rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, equal}, []hitl.NativePathTarget{first}}, true, nil},
		{"one of two named rules remains", step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{mild}, []hitl.NativePathTarget{first}}, false, nil},
		{"same rule on another file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, true, nil},
		{"another name in the project", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "saved", Write: true}}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "notes.txt", Write: true}}}, true, nil},
		{"one of two named files remains", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first, second}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, false, nil},
		{"a file in a named folder", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{in("folder/below/file", hitl.FileRemoval)}}, false, nil},
		{"another rule in a named folder", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, step{[]hitl.DetectionMatch{equal}, []hitl.NativePathTarget{in("folder/below/file", hitl.FileRemoval)}}, true, nil},
		{"a file beside a named folder", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{in("folder2/file", hitl.FileRemoval)}}, true, nil},
		{"through a link out of a named folder", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{in("folder/out/file", hitl.FileRemoval)}}, true, nil},
		{"a named folder is replaced", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{folder}}, true, func() error {
			return errors.Join(os.Rename(folder.Path, folder.Path+".before"), os.Mkdir(folder.Path, 0o755))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create review policy store", err)
			var matches []hitl.DetectionMatch
			sources := settingstest.EmptySources()
			sources.Detections = func() settings.DetectionSource { return reviewDetectionSource{matches: matches} }
			approvals := settings.NewRuleApprovalGate(store, sources)
			args := map[string]any{"command": "printf fixture"}
			req := confine.Request{Roots: []string{root}}
			call := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"}, Effects: tools.InvocationEffects{CanonicalArgs: args}}
			evaluate := func(s step) (hitl.ProposedAction, *hitl.ApprovalResult) {
				t.Helper()
				matches = s.rules
				action := hitl.ProposedAction{
					Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
					Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: call.EffectActionID(), NativePathTargets: s.files, CurrentActionReview: call.CurrentActionReview(args, req)},
					Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
				}
				if call.CurrentActionReview(args, req) != nil {
					action.Invocation.CurrentActionReview.ActionKey = hitl.ActionKeyForCurrentReview(action)
				}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate the action", err)
				return action, result
			}
			action, result := evaluate(tc.approved)
			if !result.Required() || len(result.Detections) != len(tc.approved.rules) {
				t.Fatalf("the approval must name every rule: %+v", result)
			}
			call.RecordCurrentActionReview(args, req, action, result)
			if tc.between != nil {
				testutil.FailErr(t, "change the files", tc.between())
			}
			if _, result = evaluate(tc.later); result.Required() != tc.asks {
				t.Fatalf("asked again = %t, want %t: %+v", result.Required(), tc.asks, result)
			}
		})
	}
}
