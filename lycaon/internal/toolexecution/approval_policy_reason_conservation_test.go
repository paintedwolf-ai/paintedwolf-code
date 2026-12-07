package toolexecution_test

import (
	"context"
	"encoding/json"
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
	mu            sync.Mutex
	requests      []hitl.CheckpointRequest
	plans         []*hitl.ApprovalPlan
	decline       bool
	chooseRung    hitl.ApprovalOptionRung
	gate          *settings.RuleApprovalGate
	directIP      *approvalstate.DirectIPCapabilityRuntime
	writeRootRT   *approvalstate.SandboxPathGrantRuntime
	readPathRT    *approvalstate.SandboxPathGrantRuntime
	installedDelt []hitl.AuthorityDeltaKind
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
	id := fmt.Sprintf("cp-%d", len(m.requests)+1)
	m.requests = append(m.requests, req)
	m.plans = append(m.plans, plan)
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusPending,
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
			Status:       hitl.DecisionStatusRejected,
			ResolvedBy:   "human",
			Result:       &hitl.DecisionResult{Approved: false},
		}, nil
	}
	chosen, ok := m.pickOption(plan)
	if !ok {
		return nil, fmt.Errorf("no affirmative option in plan %s", plan.ID)
	}
	m.installAuthority(req, plan, chosen)
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       hitl.DecisionStatusApproved,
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
			if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove && opt.Rung == m.chooseRung {
				return opt, true
			}
		}
	}
	if opt, ok := plan.Option(plan.RecommendedOptionID); ok && !opt.Disabled {
		return opt, true
	}
	for _, opt := range plan.Options {
		if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove {
			return opt, true
		}
	}
	return hitl.ApprovalOption{}, false
}

func (m *recordingCheckpointMgr) installAuthority(_ hitl.CheckpointRequest, _ *hitl.ApprovalPlan, option hitl.ApprovalOption) {
	for _, delta := range option.Authority {
		m.installedDelt = append(m.installedDelt, delta.Kind)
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

func (m *recordingCheckpointMgr) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = nil
	m.plans = nil
	m.installedDelt = nil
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
	profiles := append(fixtureToolProfiles(t), sandbox.ToolProfile{
		ID: "ua06",
		Tools: map[string]bool{
			"command":      true,
			"http_request": true,
			"read":         true,
		},
	})
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), profiles)
	registry := tools.NewDefaultRegistry()
	executor := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate),
		registry,
		"ua06",
	)
	directIPRT := approvalstate.NewDirectIPCapabilityRuntime()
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

// TestUA06CurlFixtureRaisesOneComposedCard replays the dev-store curl call
// (evidence.md §1.2: direct_ip + www.gutenberg.org + Approve http_request)
// and verifies it raises exactly ONE composed card, approves the in-run hop
// with zero additional cards, still asks on redirects to another origin, and
// refuses cleanly on decline.
func TestUA06CurlFixtureRaisesOneComposedCard(t *testing.T) {
	h := newUA06Harness(t, []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryTool, Pattern: "http_request", Effect: settings.ApprovalEffectAsk},
	})
	gutenbergURL, err := url.Parse("https://www.gutenberg.org/files/1342/1342-0.txt")
	testutil.FailErr(t, "parse gutenberg url", err)
	redirectURL, err := url.Parse("https://other-origin.example/redirect.txt")
	testutil.FailErr(t, "parse redirect url", err)

	handlerRan := false
	testutil.FailErr(t, "register http_request", h.registry.Register("http_request", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		handlerRan = true
		if !tc.Direct.DirectIPAuthorized {
			return "", fmt.Errorf("expected direct_ip authorized on handler")
		}
		ctx = egressgate.WithReviewedRecipients(ctx)
		ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{
			SessionID:     tc.Identity.SessionID,
			RootSessionID: tc.ChatSessionID(),
			ProjectID:     tc.Identity.ProjectID,
			ProjectDir:    tc.ActiveRootPath(),
			ToolCallID:    tc.Identity.ToolCallID,
			Image:         "http_request",
			ToolName:      "http_request",
			ActionID:      tc.EffectActionID(),
		})
		defer confine.ForgetEgressAction(tc.Identity.SessionID, tc.EffectActionID())
		if err := egressgate.AwaitHTTPHop(ctx, gutenbergURL, "GET", ""); err != nil {
			return "", fmt.Errorf("known host hop should be pre-approved: %w", err)
		}
		return "ok", nil
	}))

	args := map[string]any{
		"url":    gutenbergURL.String(),
		"method": "GET",
		"capability_request": map[string]any{
			"direct_ip": map[string]any{
				"declared_destinations": []any{"www.gutenberg.org"},
			},
		},
	}

	// 1. Approve composed card (once): exactly 1 card before run, 0 cards on known-host hop.
	h.mgr.chooseRung = hitl.ApprovalRungOnce
	out, err := h.executor.Invoke(t.Context(), "http_request", args, h.toolContext("call_ba119d37"))
	testutil.FailErr(t, "invoke curl fixture", err)
	if out != "ok" || !handlerRan {
		t.Fatalf("handler out=%q ran=%v, want ok/true", out, handlerRan)
	}
	if got := h.mgr.cardCount(); got != 1 {
		var titles []string
		for _, p := range h.mgr.plans {
			titles = append(titles, fmt.Sprintf("%s(%s)", p.Subject.Title, p.Subject.Kind))
		}
		t.Fatalf("curl fixture raised %d cards %v, want 1", got, titles)
	}
	plan := h.mgr.plans[0]
	if plan.Subject.Kind != hitl.ApprovalSubjectActionSet {
		t.Fatalf("composed curl subject kind = %q, want %q", plan.Subject.Kind, hitl.ApprovalSubjectActionSet)
	}
	var targetKinds []string
	for _, tgt := range plan.Subject.Targets {
		targetKinds = append(targetKinds, tgt.Kind)
	}
	if !slices.Contains(targetKinds, "direct_ip") {
		t.Fatalf("composed curl plan missing direct_ip target: %+v", plan.Subject.Targets)
	}
	if len(plan.Subject.Targets) < 3 {
		t.Fatalf("expected >= 3 targets (direct_ip, host, tool policy), got %d: %+v", len(plan.Subject.Targets), plan.Subject.Targets)
	}
	if raw, err := json.MarshalIndent(plan, "", "  "); err == nil {
		t.Logf("UA06_CURL_COMPOSED_CARD_JSON:\n%s", string(raw))
	}

	// 2. Verify redirect to another origin still asks from egressgate.
	ctx := egressgate.WithReviewedRecipients(t.Context())
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{
		SessionID:     "sess-ua06",
		RootSessionID: "sess-ua06",
		ProjectID:     "proj-ua06",
		ProjectDir:    h.root,
		ToolCallID:    "call_redirect",
		Image:         "http_request",
		ToolName:      "http_request",
		ActionID:      "act_redirect",
	})
	defer confine.ForgetEgressAction("sess-ua06", "act_redirect")
	egressgate.ApproveRecipient(ctx, "https://www.gutenberg.org")
	beforeRedirect := h.mgr.cardCount()
	testutil.FailErr(t, "redirect hop", egressgate.AwaitHTTPHop(ctx, redirectURL, "GET", ""))
	if h.mgr.cardCount() != beforeRedirect+1 {
		t.Fatalf("redirect to another origin raised %d cards, want 1", h.mgr.cardCount()-beforeRedirect)
	}

	// 3. Decline composed card: refuses once, handler never runs.
	h2 := newUA06Harness(t, []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryTool, Pattern: "http_request", Effect: settings.ApprovalEffectAsk},
	})
	h2.mgr.decline = true
	declinedRan := false
	testutil.FailErr(t, "register http_request", h2.registry.Register("http_request", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		declinedRan = true
		return "ok", nil
	}))
	if _, err := h2.executor.Invoke(t.Context(), "http_request", args, h2.toolContext("call_ba119d37_decline")); err == nil {
		t.Fatal("declined composed card unexpectedly succeeded")
	}
	if declinedRan {
		t.Fatal("handler ran despite declined composed card")
	}
	if got := h2.mgr.cardCount(); got != 1 {
		t.Fatalf("declined curl fixture raised %d cards, want 1", got)
	}
}

// TestUA06ComposedCardInstallAndDeclineSemantics verifies:
// - approving a composed card installs every item's grant (write_root, read_path, direct_ip, host, host_execution)
// - declining refuses the call once with no grants installed
// - an outright policy deny refuses before anything is asked (0 cards)
func TestUA06ComposedCardInstallAndDeclineSemantics(t *testing.T) {
	outsideWrite := filepath.Join(t.TempDir(), "write-dir")
	outsideRead := filepath.Join(t.TempDir(), "read-file.txt")
	testutil.FailErr(t, "mkdir outsideWrite", os.MkdirAll(outsideWrite, 0700))
	testutil.FailErr(t, "write outsideRead", os.WriteFile(outsideRead, []byte("hello"), 0600))

	args := map[string]any{
		"command": "curl https://api.example.test/v1",
		"capability_request": map[string]any{
			"write_root": []any{outsideWrite},
			"read_path":  []any{outsideRead},
			"direct_ip": map[string]any{
				"declared_destinations": []any{"api.example.test"},
			},
		},
	}

	// Approve at chat rung: every item's grant is installed, 1 card raised.
	h := newUA06Harness(t, nil)
	h.readDenyPaths = []string{outsideRead}
	h.mgr.chooseRung = hitl.ApprovalRungChat
	ran := false
	testutil.FailErr(t, "register command", h.registry.Register("command", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		ran = true
		if !tc.Direct.DirectIPAuthorized {
			return "", fmt.Errorf("direct_ip not authorized")
		}
		return "ok", nil
	}))
	out, err := h.executor.Invoke(t.Context(), "command", args, h.toolContext("call-install"))
	testutil.FailErr(t, "invoke composed approve", err)
	if out != "ok" || !ran {
		t.Fatalf("out=%q ran=%v", out, ran)
	}
	if got := h.mgr.cardCount(); got != 1 {
		t.Fatalf("composed call raised %d cards, want 1", got)
	}
	if len(h.writeRootRT.SessionWriteRoots("sess-ua06", "proj-ua06")) == 0 {
		t.Fatal("write_root grant was not installed")
	}
	if len(h.readPathRT.SessionWriteRoots("sess-ua06", "proj-ua06")) == 0 {
		t.Fatal("read_path grant was not installed")
	}

	// Decline: 1 card raised, 0 grants installed, handler never runs.
	hDecline := newUA06Harness(t, nil)
	hDecline.readDenyPaths = []string{outsideRead}
	hDecline.mgr.decline = true
	declineRan := false
	testutil.FailErr(t, "register command", hDecline.registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		declineRan = true
		return "ok", nil
	}))
	if _, err := hDecline.executor.Invoke(t.Context(), "command", args, hDecline.toolContext("call-decline")); err == nil {
		t.Fatal("declined call succeeded")
	}
	if declineRan {
		t.Fatal("declined call ran handler")
	}
	if got := hDecline.mgr.cardCount(); got != 1 {
		t.Fatalf("declined call raised %d cards, want 1", got)
	}
	if len(hDecline.writeRootRT.SessionWriteRoots("sess-ua06", "proj-ua06")) != 0 {
		t.Fatal("declined call installed write_root grant")
	}
	if len(hDecline.readPathRT.SessionWriteRoots("sess-ua06", "proj-ua06")) != 0 {
		t.Fatal("declined call installed read_path grant")
	}

	// Outright policy deny refuses BEFORE anything is asked (0 cards).
	hDeny := newUA06Harness(t, []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectDeny},
	})
	testutil.FailErr(t, "register command", hDeny.registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		t.Fatal("denied call ran handler")
		return "", nil
	}))
	if _, err := hDeny.executor.Invoke(t.Context(), "command", args, hDeny.toolContext("call-deny")); err == nil {
		t.Fatal("denied call succeeded")
	}
	if got := hDeny.mgr.cardCount(); got != 0 {
		t.Fatalf("outright policy deny raised %d cards before refusing, want 0", got)
	}
}

// TestI5OneCardPerCallRandomizedProperty verifies systemic invariant I5
// ("One tool call raises at most one card before it runs") across randomized
// combinations of write roots, read paths, direct network, known hosts,
// package installs, host execution, and tool policy asks.
func TestI5OneCardPerCallRandomizedProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("I5_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse I5_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))

	for iter := 0; iter < 32; iter++ {
		withToolPolicy := rng.Intn(2) == 1
		isHTTP := rng.Intn(2) == 1
		numWriteRoots := rng.Intn(3)
		numReadPaths := rng.Intn(3)
		withDirectIP := rng.Intn(2) == 1
		withKnownHost := rng.Intn(2) == 1
		withHostExec := !isHTTP && rng.Intn(2) == 1
		withPkgInstall := !isHTTP && !withDirectIP && !withHostExec && rng.Intn(3) == 0

		var rules []settings.ApprovalRule
		toolName := "command"
		if isHTTP {
			toolName = "http_request"
		}
		if withToolPolicy {
			rules = append(rules, settings.ApprovalRule{
				Category: settings.ApprovalCategoryTool,
				Pattern:  toolName,
				Effect:   settings.ApprovalEffectAsk,
			})
		}
		h := newUA06Harness(t, rules)
		h.mgr.chooseRung = hitl.ApprovalRungOnce

		host := fmt.Sprintf("host-%d.example.test", iter)
		// Draw URL and declared-destination forms from the general form generator
		// (https URL, plain http URL, explicit-port URL, bare host, host:port).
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
		var inRunHopURLs []string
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

		testutil.FailErr(t, "register "+toolName, h.registry.Register(toolName, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			if len(inRunHopURLs) > 0 {
				hopCtx := egressgate.WithAttribution(ctx, tools.HTTPRequestEgressAttribution(tc))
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

		args := map[string]any{}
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
			args["command"] = fmt.Sprintf("echo iter-%d", iter)
		}

		capReq := map[string]any{}
		if !isHTTP && numWriteRoots > 0 {
			roots := make([]any, 0, numWriteRoots)
			for i := 0; i < numWriteRoots; i++ {
				dir := filepath.Join(t.TempDir(), fmt.Sprintf("w-%d-%d", iter, i))
				testutil.FailErr(t, "mkdir write root", os.MkdirAll(dir, 0700))
				roots = append(roots, dir)
			}
			capReq["write_root"] = roots
		}
		if !isHTTP && numReadPaths > 0 {
			paths := make([]any, 0, numReadPaths)
			for i := 0; i < numReadPaths; i++ {
				file := filepath.Join(t.TempDir(), fmt.Sprintf("r-%d-%d.txt", iter, i))
				testutil.FailErr(t, "write read file", os.WriteFile(file, []byte("x"), 0600))
				paths = append(paths, file)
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

		_, err := h.executor.Invoke(t.Context(), toolName, args, h.toolContext(fmt.Sprintf("i5-call-%d", iter)))
		if err != nil {
			t.Fatalf("seed=%d iter=%d tool=%s (write=%d read=%d directIP=%v host=%v hostExec=%v pkg=%v policy=%v): invoke error: %v",
				seed, iter, toolName, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, withPkgInstall, withToolPolicy, err)
		}
		if cards := h.mgr.cardCount(); cards > 1 {
			t.Fatalf("I5 VIOLATION seed=%d iter=%d tool=%s (write=%d read=%d directIP=%v host=%v hostExec=%v pkg=%v policy=%v): raised %d cards before run, want <= 1",
				seed, iter, toolName, numWriteRoots, numReadPaths, withDirectIP, withKnownHost, withHostExec, withPkgInstall, withToolPolicy, cards)
		}
	}
}
