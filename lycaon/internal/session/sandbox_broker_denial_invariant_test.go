package session

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant: a denied capability ask leaves no authority, leases, or cached grants across broker entry points.
const denialInvariantChat = "chat-denial-invariant"

// denialInvariantCheckpoints denies every ask, counts how many were raised and
// keeps the approval plan each one minted.
type denialInvariantCheckpoints struct {
	*hitl.Checkpoints
	asks     int
	guidance string
	plans    []*hitl.ApprovalPlan
}

func (c *denialInvariantCheckpoints) RequestCheckpoint(ctx context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.asks++
	c.plans = append(c.plans, req.ApprovalPlan)
	response, err := c.Checkpoints.RequestCheckpoint(ctx, req)
	if err != nil {
		return nil, err
	}
	_, err = c.ResolveCheckpoint(ctx, req.SessionID, response.CheckpointID, api.CheckpointKindToolApproval, &hitl.DecisionResult{Comments: c.guidance}, nil)
	return response, err
}

// The fixture reports every port as served by this chat.
type denialInvariantProvenance struct{}

func (denialInvariantProvenance) IsSessionOwned(context.Context, string, string, uint16) (bool, ProvenanceEvidence) {
	return true, ProvenanceEvidence{}
}
func (denialInvariantProvenance) HeldByOther(context.Context, string, string, uint16) bool {
	return false
}

// denialInvariantStores holds every capability store a sandbox broker writes.
type denialInvariantStores struct {
	listen, loopback *approvalstate.SandboxPortGrantRuntime
	write, read      *approvalstate.SandboxPathGrantRuntime
	ruleGate         *settings.RuleApprovalGate
	store            *sessionstore.Repositories
	invokingSession  string
	checkpoints      *denialInvariantCheckpoints
	host             *Host
	ctx              context.Context
}

func newDenialInvariantStores(t *testing.T) *denialInvariantStores {
	t.Helper()
	database := testdbfixture.Open(t, "denial-lifecycle.db")
	testdbseed.InsertSessionWithRoot(t, database, denialInvariantChat, testdbseed.DefaultProjectID, t.TempDir())
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)
	checkpoints := hitl.NewCheckpoints(hitl.NewSQLStore(database), nil, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}})
	checkpoints.SetCheckpointExpiry(func() time.Duration { return 0 })
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create denial invariant approval store", err)
	ruleGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(ruleGate.Close)

	listen := approvalstate.NewSandboxPortGrantRuntime()
	listen.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionListen)
	loopback := approvalstate.NewSandboxPortGrantRuntime()
	loopback.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionConnect)
	write := approvalstate.NewSandboxPathGrantRuntime()
	write.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	read := approvalstate.NewSandboxPathGrantRuntime()
	read.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	return &denialInvariantStores{
		listen: listen, loopback: loopback,
		write: write, read: read,
		ruleGate:    ruleGate,
		checkpoints: &denialInvariantCheckpoints{Checkpoints: checkpoints}, ctx: ctx,
		host:  NewHost(sessionstore.NewSQL(database), Models{Limits: settings.DefaultSessionLimits()}, nil),
		store: sessionstore.NewSQL(database), invokingSession: denialInvariantChat,
	}
}

func (s *denialInvariantStores) userDirection(t *testing.T) {
	t.Helper()
	_, err := s.host.Runner.Instructions.Apply(s.ctx, denialInvariantChat, promptinput.Input{TurnKind: turnkind.User, Text: "Fix the request and try again."})
	testutil.FailErr(t, "apply new user direction", err)
}

// authority lists every lease or grant any store holds for the chat.
func (s *denialInvariantStores) authority() []string {
	var held []string
	for _, port := range []struct {
		name string
		rt   *approvalstate.SandboxPortGrantRuntime
	}{{"listen", s.listen}, {"loopback connect", s.loopback}} {
		if granted, ports := port.rt.SessionPortsForProject(denialInvariantChat, ""); granted {
			held = append(held, fmt.Sprintf("%s session port lease %v", port.name, ports))
		}
	}
	for _, path := range []struct {
		name string
		rt   *approvalstate.SandboxPathGrantRuntime
	}{{"write root", s.write}, {"read path", s.read}} {
		if roots := path.rt.SessionWriteRoots(denialInvariantChat, ""); len(roots) > 0 {
			held = append(held, fmt.Sprintf("%s session lease %v", path.name, roots))
		}
	}
	// A write grant for one file opens no root, so only the gate lists it.
	for _, grant := range s.ruleGate.PathGrants(denialInvariantChat, "") {
		if grant.Access == pathgrant.AccessWrite && !grant.Tree {
			held = append(held, fmt.Sprintf("write file session lease %v", grant.Path))
		}
	}
	return held
}

func TestDenialInvariantAuthorityDetectsGrantedPortsAndPaths(t *testing.T) {
	s := newDenialInvariantStores(t)
	if held := s.authority(); len(held) != 0 {
		t.Fatalf("clean stores reported authority: %v", held)
	}
	grantedWrite := t.TempDir()
	grantedFile := filepath.Join(t.TempDir(), "granted.txt")
	grantedRead := t.TempDir()
	for _, grant := range []hitl.ApprovalGrant{
		{
			ID: "g-listen", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: denialInvariantChat,
			Predicate: hitl.ApprovalGrantPredicate{
				Category:  hitl.ApprovalGrantCategoryLocalPort,
				Pattern:   "listen:8081",
				LocalPort: &hitl.LocalPort{Port: 8081, Listen: true},
			},
		},
		{
			ID: "g-connect", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: denialInvariantChat,
			Predicate: hitl.ApprovalGrantPredicate{
				Category:  hitl.ApprovalGrantCategoryLocalPort,
				Pattern:   "connect:8082",
				LocalPort: &hitl.LocalPort{Port: 8082, Connect: true},
			},
		},
		{
			ID: "g-write", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: denialInvariantChat,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  grantedWrite,
				Path:     &pathgrant.Path{Path: grantedWrite, Access: pathgrant.AccessWrite, Tree: true},
			},
		},
		{
			ID: "g-write-file", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: denialInvariantChat,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  grantedFile,
				Path:     &pathgrant.Path{Path: grantedFile, Access: pathgrant.AccessWrite},
			},
		},
		{
			ID: "g-read", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: denialInvariantChat,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  grantedRead,
				Path:     &pathgrant.Path{Path: grantedRead, Access: pathgrant.AccessRead},
			},
		},
	} {
		created, err := s.ruleGate.ApplyGrant(grant)
		testutil.FailErr(t, "apply grant "+grant.ID, err)
		if !created {
			t.Fatalf("grant %s was not applied", grant.ID)
		}
	}
	held := strings.Join(s.authority(), "\n")
	for _, want := range []string{"listen session port lease", "loopback connect session port lease", "write root session lease", "write file session lease", "read path session lease"} {
		if !strings.Contains(held, want) {
			t.Fatalf("authority() failed to observe %q; got:\n%s", want, held)
		}
	}
}

type denialInvariantOutcome struct {
	raised, authorized, denied bool
}

// denialInvariantCase drives one broker entry point; the name is the
// "<BrokerType>.<Method>" the structural check matches against.
type denialInvariantCase struct {
	name    string
	request func(ctx context.Context, s *denialInvariantStores, toolCallID string) (denialInvariantOutcome, error)
}

func denialInvariantCases(t *testing.T) []denialInvariantCase {
	t.Helper()
	strict := func(string) gate.Posture { return gate.PostureStrict }
	projectDir := t.TempDir()
	outsideWriteRoot := filepath.Join(brokerOutsideDirectory(t), "outside")
	outsidePath := filepath.Join(t.TempDir(), "outside")
	ports := []uint16{8000}
	return []denialInvariantCase{
		{name: "LocalNetworkCheckpointBroker.AwaitListen", request: func(ctx context.Context, s *denialInvariantStores, call string) (denialInvariantOutcome, error) {
			b := &LocalNetworkCheckpointBroker{Checkpoints: s.checkpoints, Store: s.store.Sessions, Listen: s.listen, Posture: strict}
			res, err := b.AwaitListen(ctx, tools.LocalListenAsk{SessionID: s.invokingSession, ToolCallID: call, ProjectDir: projectDir, Ports: ports})
			return denialInvariantOutcome{res.Raised, res.Authorized, res.Denied}, err
		}},
		{name: "LocalNetworkCheckpointBroker.AwaitLoopback", request: func(ctx context.Context, s *denialInvariantStores, call string) (denialInvariantOutcome, error) {
			b := &LocalNetworkCheckpointBroker{Checkpoints: s.checkpoints, Store: s.store.Sessions, Loopback: s.loopback,
				Provenance: denialInvariantProvenance{}, Posture: strict}
			res, err := b.AwaitLoopback(ctx, tools.LoopbackConnectAsk{SessionID: s.invokingSession, ToolCallID: call, ProjectDir: projectDir, Ports: ports})
			return denialInvariantOutcome{res.Raised, res.Authorized, res.Denied}, err
		}},
		{name: "LocalNetworkCheckpointBroker.AwaitCombined", request: func(ctx context.Context, s *denialInvariantStores, call string) (denialInvariantOutcome, error) {
			b := &LocalNetworkCheckpointBroker{Checkpoints: s.checkpoints, Store: s.store.Sessions, Listen: s.listen, Loopback: s.loopback,
				Provenance: denialInvariantProvenance{}, Posture: strict}
			res, err := b.AwaitCombined(ctx, tools.LocalNetworkAsk{SessionID: s.invokingSession, ToolCallID: call, ProjectDir: projectDir,
				ListenPorts: ports, ConnectPorts: ports})
			return denialInvariantOutcome{res.Raised, res.Authorized, res.Denied}, err
		}},
		{name: "WriteRootCheckpointBroker.Authorize", request: func(ctx context.Context, s *denialInvariantStores, call string) (denialInvariantOutcome, error) {
			b := &WriteRootCheckpointBroker{Checkpoints: s.checkpoints, Store: s.store.Sessions, Runtime: s.write, ReadRuntime: s.read, Posture: strict}
			res, err := b.Authorize(ctx, command.SandboxWriteRootAsk{SessionID: s.invokingSession, ToolCallID: call, ProjectDir: projectDir,
				ProposedWriteRoot: outsideWriteRoot})
			return denialInvariantOutcome{res.Raised, res.Authorized, res.Denied}, err
		}},
		{name: "WriteRootCheckpointBroker.AuthorizeRead", request: func(ctx context.Context, s *denialInvariantStores, call string) (denialInvariantOutcome, error) {
			b := &WriteRootCheckpointBroker{Checkpoints: s.checkpoints, Store: s.store.Sessions, Runtime: s.write, ReadRuntime: s.read, Posture: strict}
			res, err := b.AuthorizeRead(ctx, command.SandboxReadPathAsk{SessionID: s.invokingSession, ToolCallID: call, ProjectDir: projectDir,
				ProposedReadPath: outsidePath, ReadDenyPaths: []string{outsidePath}})
			return denialInvariantOutcome{res.Raised, res.Authorized, res.Denied}, err
		}},
	}
}

func TestSandboxBrokerDenialLeavesNoAuthority(t *testing.T) {
	t.Parallel()

	for _, tc := range denialInvariantCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newDenialInvariantStores(t)
			ctx := s.ctx

			first, err := tc.request(ctx, s, "call-1")
			testutil.FailErr(t, tc.name+" first request", err)
			if first.authorized {
				t.Fatalf("%s authorized a strict-posture request without an approving decision (asks=%d, outcome %+v); "+
					"strict posture must ask the human before granting, or, if the request is already covered, change this case to one strict posture asks about", tc.name, s.checkpoints.asks, first)
			}
			if s.checkpoints.asks != 1 || !first.raised {
				t.Fatalf("%s raised %d asks (outcome %+v), want exactly one denied ask; the fixture no longer reaches the human ask, so update this case to a request strict posture asks about", tc.name, s.checkpoints.asks, first)
			}
			if held := s.authority(); len(held) > 0 {
				t.Fatalf("%s recorded authority before or without human approval: %v survives a denied ask. "+
					"Record leases and grants only after an approving decision (evaluate the gate first; never grant ahead of gate.Evaluate or the checkpoint)", tc.name, held)
			}

			retry, err := tc.request(ctx, s, "call-2")
			testutil.FailErr(t, tc.name+" identical retry", err)
			if retry.authorized {
				t.Fatalf("%s authorized an identical retry after the human denied it (asks=%d, outcome %+v); a denial must not leave authority a retry can ride", tc.name, s.checkpoints.asks, retry)
			}
			if !retry.denied || s.checkpoints.asks != 1 {
				t.Fatalf("%s neither re-asked nor refused an identical retry after a denial (asks=%d, outcome %+v); a retry must reach the human or the recorded denial", tc.name, s.checkpoints.asks, retry)
			}
			if held := s.authority(); len(held) > 0 {
				t.Fatalf("%s recorded authority on a retry of a denied ask: %v; record authority only after an approving decision", tc.name, held)
			}

			s.userDirection(t)
			asksBefore := s.checkpoints.asks
			again, err := tc.request(ctx, s, "call-3")
			testutil.FailErr(t, tc.name+" retry after a new user turn", err)
			if again.authorized || s.checkpoints.asks != asksBefore+1 || !again.raised {
				t.Fatalf("%s did not ask the human again for an identical request after a new user turn (asks %d -> %d, outcome %+v); "+
					"a denial must be remembered as a denial, never as a lease that silently covers the next attempt", tc.name, asksBefore, s.checkpoints.asks, again)
			}
			if held := s.authority(); len(held) > 0 {
				t.Fatalf("%s recorded authority on a denied re-ask: %v; record authority only after an approving decision", tc.name, held)
			}
		})
	}
}

// Every sandbox capability ask lets the person stop asking for the rest of the
// chat: a chat lease, or a quiet rung where the card has no chat lease.
func TestSandboxBrokerAsksOfferChatStop(t *testing.T) {
	t.Parallel()
	for _, tc := range denialInvariantCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newDenialInvariantStores(t)
			_, err := tc.request(s.ctx, s, "call-quiet")
			testutil.FailErr(t, tc.name+" request", err)
			if len(s.checkpoints.plans) != 1 || s.checkpoints.plans[0] == nil {
				t.Fatalf("%s minted %d approval plans, want one", tc.name, len(s.checkpoints.plans))
			}
			if n := chatStopOptions(s.checkpoints.plans[0].Options); n != 1 {
				t.Fatalf("%s plan (subject %s) offers %d chat stop options, want 1", tc.name, s.checkpoints.plans[0].Subject.Kind, n)
			}
		})
	}
}

// chatStopOptions counts the enabled options that stop asking for the rest of
// the chat.
func chatStopOptions(options []hitl.ApprovalOption) int {
	n := 0
	for _, option := range options {
		if option.Rung == hitl.ApprovalRungChat && !option.Disabled &&
			(option.Kind == hitl.ApprovalOptionLease || option.Kind == hitl.ApprovalOptionQuiet) {
			n++
		}
	}
	return n
}

func TestSandboxBrokerAttachedDirectionRenewsReview(t *testing.T) {
	for _, tc := range denialInvariantCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			s := newDenialInvariantStores(t)
			s.checkpoints.guidance = "Correct the request and ask again."
			for i := 0; i < 2; i++ {
				answer, err := tc.request(s.ctx, s, fmt.Sprintf("call-%d", i))
				testutil.FailErr(t, "redirected request", err)
				if !answer.denied || answer.authorized || s.checkpoints.asks != i+1 {
					t.Fatalf("request %d: %+v, asks=%d", i, answer, s.checkpoints.asks)
				}
			}
			if held := s.authority(); len(held) != 0 {
				t.Fatalf("direction installed authority: %v", held)
			}
		})
	}
}

func TestSandboxCombinedDenialSuppressesConstituents(t *testing.T) {
	s := newDenialInvariantStores(t)
	cases := denialInvariantCases(t)
	_, err := cases[2].request(s.ctx, s, "combined")
	testutil.FailErr(t, "combined request", err)
	for _, tc := range cases[:2] {
		answer, err := tc.request(s.ctx, s, tc.name)
		testutil.FailErr(t, "constituent retry", err)
		if !answer.denied || answer.authorized || s.checkpoints.asks != 1 {
			t.Fatalf("%s: %+v, asks=%d", tc.name, answer, s.checkpoints.asks)
		}
	}
	s.userDirection(t)
	_, err = cases[0].request(s.ctx, s, "renewed-listener")
	testutil.FailErr(t, "renewed listener", err)
	if s.checkpoints.asks != 2 {
		t.Fatalf("renewed listener asks=%d", s.checkpoints.asks)
	}
}

func TestSandboxWorkerDenialRenewsFromRootDirection(t *testing.T) {
	for _, tc := range denialInvariantCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			s := newDenialInvariantStores(t)
			parent, err := s.store.Sessions.Get(s.ctx, denialInvariantChat)
			testutil.FailErr(t, "read root", err)
			child, err := s.store.Sessions.CreateChild(s.ctx, parent, api.SpawnChildRequest{AgentType: "investigator", Prompt: "Review the operation."})
			testutil.FailErr(t, "create worker", err)
			s.invokingSession = child.ID
			_, err = tc.request(s.ctx, s, "worker-denied")
			testutil.FailErr(t, "worker request", err)
			s.invokingSession = denialInvariantChat
			answer, err := tc.request(s.ctx, s, "root-retry")
			testutil.FailErr(t, "root retry", err)
			if !answer.denied || s.checkpoints.asks != 1 {
				t.Fatalf("worker denial did not suppress root: %+v, asks=%d", answer, s.checkpoints.asks)
			}
			s.userDirection(t)
			s.invokingSession = child.ID
			_, err = tc.request(s.ctx, s, "worker-renewed")
			testutil.FailErr(t, "renewed worker request", err)
			if s.checkpoints.asks != 2 {
				t.Fatalf("root input did not renew worker review: asks=%d", s.checkpoints.asks)
			}
		})
	}
}

// TestSandboxBrokerDenialInvariantCoversEveryAskEntryPoint fails when a broker
// gains an ask entry point, or a new type raises sandbox asks, without a case
// in denialInvariantCases.
func TestSandboxBrokerDenialInvariantCoversEveryAskEntryPoint(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	testutil.FailErr(t, "glob session package sources", err)
	fset := token.NewFileSet()
	entryPoints := map[string]bool{}
	askRaisers := map[string]bool{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		testutil.FailErr(t, "parse "+path, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			recv := denialInvariantReceiverName(fn.Recv.List[0].Type)
			if recv == "" {
				continue
			}
			if denialInvariantCallsAwaitSandboxAsk(fn) {
				askRaisers[recv] = true
			}
			if strings.HasSuffix(recv, "CheckpointBroker") && fn.Name.IsExported() && denialInvariantIsAskEntryPoint(fn) {
				entryPoints[recv+"."+fn.Name.Name] = true
			}
		}
	}

	covered := map[string]bool{}
	coveredTypes := map[string]bool{}
	for _, tc := range denialInvariantCases(t) {
		covered[tc.name] = true
		coveredTypes[strings.SplitN(tc.name, ".", 2)[0]] = true
	}
	var missing, stale, uncoveredRaisers []string
	for name := range entryPoints {
		if !covered[name] {
			missing = append(missing, name)
		}
	}
	for name := range covered {
		if !entryPoints[name] {
			stale = append(stale, name)
		}
	}
	for recv := range askRaisers {
		if !coveredTypes[recv] {
			uncoveredRaisers = append(uncoveredRaisers, recv)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	sort.Strings(uncoveredRaisers)
	if len(missing) > 0 {
		t.Errorf("broker ask entry points without a denial-invariant case: %v; add a case to denialInvariantCases that drives it in strict posture against a denying checkpoint", missing)
	}
	if len(stale) > 0 {
		t.Errorf("denial-invariant cases name entry points that no longer exist: %v; rename or remove them", stale)
	}
	if len(uncoveredRaisers) > 0 {
		t.Errorf("types raising sandbox asks without a denial-invariant case: %v; add a case for each exported ask entry point", uncoveredRaisers)
	}
	if !askRaisers["LocalNetworkCheckpointBroker"] {
		t.Error("the structural scan found no ask raised by LocalNetworkCheckpointBroker; the scan no longer recognizes sandbox asks, so fix denialInvariantCallsAwaitSandboxAsk")
	}

	// Verify each case in denialInvariantCases actually calls the declared method name.
	testFile, err := parser.ParseFile(fset, "sandbox_broker_denial_invariant_test.go", nil, 0)
	testutil.FailErr(t, "parse denial invariant test file", err)
	var casesFn *ast.FuncDecl
	for _, decl := range testFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "denialInvariantCases" {
			casesFn = fn
			break
		}
	}
	if casesFn == nil {
		t.Fatal("denialInvariantCases declaration not found")
	}
	checkedCases := 0
	ast.Inspect(casesFn.Body, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		var caseName string
		var reqExpr ast.Expr
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			if key.Name == "name" {
				if bl, ok := kv.Value.(*ast.BasicLit); ok {
					caseName = strings.Trim(bl.Value, `"`)
				}
			}
			if key.Name == "request" {
				reqExpr = kv.Value
			}
		}
		if caseName == "" || reqExpr == nil {
			return true
		}
		parts := strings.SplitN(caseName, ".", 2)
		if len(parts) != 2 {
			t.Errorf("invalid case name %q", caseName)
			return false
		}
		checkedCases++
		wantMethod := parts[1]
		calledMethod := false
		ast.Inspect(reqExpr, func(inner ast.Node) bool {
			call, ok := inner.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == wantMethod {
				calledMethod = true
				return false
			}
			return true
		})
		if !calledMethod {
			t.Errorf("case %q does not invoke method %q in its request driver", caseName, wantMethod)
		}
		return false
	})
	if checkedCases != len(covered) {
		t.Errorf("AST driver check inspected %d cases, want %d", checkedCases, len(covered))
	}
}

func denialInvariantReceiverName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

// denialInvariantIsAskEntryPoint matches func(ctx, <pkg>.<Name>Ask) (..., error).
func denialInvariantIsAskEntryPoint(fn *ast.FuncDecl) bool {
	params := fn.Type.Params.List
	if len(params) != 2 || len(params[0].Names) > 1 || len(params[1].Names) > 1 {
		return false
	}
	sel, ok := params[1].Type.(*ast.SelectorExpr)
	if !ok || !strings.HasSuffix(sel.Sel.Name, "Ask") {
		return false
	}
	results := fn.Type.Results
	if results == nil || len(results.List) == 0 {
		return false
	}
	last, ok := results.List[len(results.List)-1].Type.(*ast.Ident)
	return ok && last.Name == "error"
}

func denialInvariantCallsAwaitSandboxAsk(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "awaitSandboxAsk" {
				found = true
			}
		}
		return !found
	})
	return found
}

func TestSandboxAskAnswerCarriesWhoEndedANonHumanRejection(t *testing.T) {
	for _, tc := range []struct {
		resolvedBy string
		cause      isolation.PathDenialCause
		recorded   string
	}{
		{authzledger.ResolvedByHuman, isolation.PathDenialUserDeclined, ""},
		{authzledger.ResolvedByPolicy, isolation.PathDenialNonHumanRejected, authzledger.ResolvedByPolicy},
		{authzledger.ResolvedByUserStop, isolation.PathDenialNonHumanRejected, authzledger.ResolvedByUserStop},
	} {
		got := sandboxAskAnswer(&hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: tc.resolvedBy})
		if !got.Denied || got.DenialCause != tc.cause || got.ResolvedBy != tc.recorded {
			t.Errorf("%s: resolution = %+v, want cause %s resolved by %q", tc.resolvedBy, got, tc.cause, tc.recorded)
		}
	}
}

// ruleAuthority answers Evaluate and fails the test on any other use.
type ruleAuthority struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
	err    error
	calls  int
}

func (*ruleAuthority) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds { return nil }

func (a *ruleAuthority) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	a.calls++
	return a.result, a.err
}

type deniedRecorder struct {
	authzledger.Recorder
	denied []authzledger.ToolDeniedRecord
}

func (r *deniedRecorder) AppendToolDenied(_ context.Context, rec authzledger.ToolDeniedRecord) {
	r.denied = append(r.denied, rec)
}

func readBroker(t *testing.T, authority hitl.ApprovalGate, recorder authzledger.Recorder) *WriteRootCheckpointBroker {
	t.Helper()
	return &WriteRootCheckpointBroker{
		Store:             testutil.StandaloneChats{},
		Checkpoints:       unusedWriteRootCheckpoints{t: t},
		Runtime:           approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime:       approvalstate.NewSandboxPathGrantRuntime(),
		Authority:         authority,
		Authz:             recorder,
		ApprovalsDisabled: func(string) bool { return true },
	}
}

func TestAuthorizeReadAppliesDenyRulesToUnprotectedPathsAndRecordsThem(t *testing.T) {
	matches := []hitl.ApprovalRuleMatch{
		{Category: string(settings.ApprovalCategoryPath), Pattern: "*.txt", Effect: "deny", UnitID: "rules/a"},
		{Category: string(settings.ApprovalCategoryPath), Pattern: "notes/*", Effect: "deny", UnitID: "rules/b"},
	}
	authority := &ruleAuthority{result: &hitl.ApprovalResult{Denied: true, DenyCode: policycode.ApprovalRuleDenied, MatchedRules: matches}}
	recorder := &deniedRecorder{}
	path := filepath.Join(t.TempDir(), "notes", "a.txt")

	got, err := readBroker(t, authority, recorder).AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "sess", ProposedReadPath: path})
	testutil.FailErr(t, "authorize read", err)
	if got.Authorized || got.DenialCause != isolation.PathDenialApprovalRule || len(got.DeniedRules) != 2 {
		t.Fatalf("result = %+v, want both deny rules", got)
	}
	if len(recorder.denied) != 1 || recorder.denied[0].Tool != "read_path" || recorder.denied[0].RejectCode != policycode.ApprovalRuleDenied.String() || len(recorder.denied[0].ApprovalRules) != 2 {
		t.Fatalf("recorded denials = %+v", recorder.denied)
	}
}

// A deny rule holds where its folder lies, and before any saved approval.
func TestBrokersHoldADenyRuleInItsOwnFolder(t *testing.T) {
	var folders []projectroot.RootRef
	for i, id := range []string{"primary", "second"} {
		folder := projectroot.RootRef{ID: id, Path: brokerOutsideDirectory(t), IsPrimary: i == 0}
		testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Join(folder.Path, settingsoverlay.DirName()), 0o755))
		folders = append(folders, folder)
	}
	rules := filepath.Join(folders[1].Path, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals)
	testutil.FailErr(t, "write rules", os.WriteFile(rules, []byte("rules:\n  - {category: path, pattern: 'data/**', effect: deny}\n"), 0o600))
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	gateOf := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	broker := readBroker(t, gateOf, nil)
	broker.Runtime.SetPathGrantsSource(gateOf.PathGrants, pathgrant.AccessWrite)
	_, err = gateOf.ApplyGrant(hitl.ApprovalGrant{
		ID: "second", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "sess", ProjectID: "project",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath, Pattern: folders[1].Path,
			Path: &pathgrant.Path{Path: folders[1].Path, Access: pathgrant.AccessWrite, Tree: true},
		},
	})
	testutil.FailErr(t, "approve the second folder", err)
	attached := tools.ToolContext{Source: tools.InvocationSource{Roots: folders}}.RuleFolders()
	for _, tc := range []struct {
		path   string
		denied bool
	}{
		{filepath.Join(folders[0].Path, "data", "a"), false},
		{filepath.Join(folders[1].Path, "data", "a"), true},
		{filepath.Join(folders[1].Path, "other", "a"), false},
	} {
		read, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
			SessionID: "sess", ProjectID: "project", ProjectDir: folders[0].Path, ProposedReadPath: tc.path, Folders: attached,
		})
		testutil.FailErr(t, "authorize read", err)
		write, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "sess", ProjectID: "project", ProjectDir: folders[0].Path, ProposedWriteRoot: tc.path, Folders: attached,
		})
		testutil.FailErr(t, "authorize write", err)
		if read.Denied != tc.denied || write.Denied != tc.denied || read.Authorized == tc.denied || write.Authorized == tc.denied {
			t.Errorf("%s: read = %+v, write = %+v, want denied %v", tc.path, read, write, tc.denied)
		}
	}
}

func TestAuthorizeReadFailsClosedWhenRulesCannotBeEvaluated(t *testing.T) {
	errRules := errors.New("rules unavailable")
	authority := &ruleAuthority{err: errRules}
	broker := readBroker(t, authority, nil)
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "sess", ProposedReadPath: filepath.Join(t.TempDir(), "id_rsa")})
	if !errors.Is(err, errRules) || got.Authorized {
		t.Fatalf("result = %+v, err = %v; want the evaluation error and no grant", got, err)
	}
	if len(broker.ReadRuntime.SessionWriteRoots("sess", "")) != 0 {
		t.Fatal("an unevaluated read was granted to the chat")
	}
}
