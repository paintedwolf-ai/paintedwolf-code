package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWriteRootPlanBindsProjectIDOnDurableGrants(t *testing.T) {
	t.Parallel()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	broker := &WriteRootCheckpointBroker{
		Runtime:   approvalstate.NewSandboxPathGrantRuntime(),
		Authority: authority,
	}
	projectID := "proj-write-root"
	projectDir := t.TempDir()
	proposed := pathgrant.Canonical(filepath.Join(t.TempDir(), "buildx"))
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran:   gate.ProducerFilePath | gate.ProducerLease,
		File: &gate.FileTarget{
			Path: proposed, Mode: gate.ModeWrite,
			OutsideRoots: true,
		},
	}, gate.PostureBalanced)
	card, err := broker.buildWriteRootCard(
		command.SandboxWriteRootAsk{
			SessionID: "sess", ProjectID: projectID, ProjectDir: projectDir,
			ToolName: "command", Command: "docker build .",
		},
		"sess", "sess", projectDir, pathgrant.Subject{Path: proposed, Access: pathgrant.AccessWrite},
		confine.WriteSubject{Kind: confine.WriteSubjectOrdinary},
		decision, nil,
		nil,
	)
	testutil.FailErr(t, "buildWriteRootCard", err)
	action, plan := card.Action, card.Plan
	if action.Scope.ProjectID != projectID {
		t.Fatalf("action.Scope.ProjectID = %q, want %q", action.Scope.ProjectID, projectID)
	}
	var day *hitl.ApprovalOption
	for i := range plan.Options {
		opt := &plan.Options[i]
		if opt.Kind == hitl.ApprovalOptionLease && opt.Rung == hitl.ApprovalRungDay {
			day = opt
		}
		for _, delta := range opt.Authority {
			if delta.Grant == nil {
				continue
			}
			if delta.Grant.Scope != hitl.ApprovalGrantScopeProject {
				continue
			}
			if delta.Grant.ProjectID != projectID {
				t.Fatalf("%s grant %q project_id = %q, want %q", opt.Rung, delta.Grant.ID, delta.Grant.ProjectID, projectID)
			}
		}
	}
	if day == nil {
		t.Fatal("missing day lease")
	}
	var durable *hitl.ApprovalGrant
	for _, delta := range day.Authority {
		if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil {
			durable = delta.Grant
			break
		}
	}
	if durable == nil {
		t.Fatalf("day option has no durable grant: %+v", day.Authority)
	}
	// The Day rung bounds this grant to one day; the Chat rung keeps it for the chat.
	for _, opt := range plan.Options {
		if opt.Kind != hitl.ApprovalOptionLease || opt.Group != "" {
			continue
		}
		for _, delta := range opt.Authority {
			if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil || delta.Grant.Predicate.Path == nil {
				continue
			}
			want := 0
			if opt.Rung == hitl.ApprovalRungDay {
				want = hitl.DayRungTTLSeconds
			}
			if delta.TTLSeconds != want {
				t.Fatalf("%s write-root grant delta ttl = %d, want %d", opt.Rung, delta.TTLSeconds, want)
			}
		}
	}
	durable.GrantedByPersonID = testutil.HostOwner().ID
	if _, err := authority.ApplyGrant(*durable); err != nil {
		t.Fatalf("ApplyGrant day write_root: %v", err)
	}
}

func TestWriteRootAuthorizeSkipsCardWhenOverlayCovers(t *testing.T) {
	t.Parallel()
	missing := pathgrant.Canonical(filepath.Join(t.TempDir(), "not-yet-created"))
	rt := approvalstate.NewSandboxPathGrantRuntime()
	rt.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
		if session != "sess" {
			return nil
		}
		return []pathgrant.Path{{Path: missing, Access: pathgrant.AccessWrite, Tree: true}}
	}, pathgrant.AccessWrite)
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     rt,
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: missing,
	})
	testutil.FailErr(t, "Authorize covered overlay", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("live write-root lease should authorize without a card: %+v", got)
	}
}

// A worker uses the write roots its chat approved without asking again.
func TestWorkerUsesItsChatsApprovedWriteRoot(t *testing.T) {
	t.Parallel()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	child, err := store.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)
	approved := pathgrant.Canonical(filepath.Join(t.TempDir(), "approved"))
	rt := approvalstate.NewSandboxPathGrantRuntime()
	rt.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
		if session != parent.ID {
			return nil
		}
		return []pathgrant.Path{{Path: approved, Access: pathgrant.AccessWrite, Tree: true}}
	}, pathgrant.AccessWrite)
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: rt, Store: store.Sessions}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: child.ID, ParentSessionID: parent.ID, ProposedWriteRoot: approved,
	})
	testutil.FailErr(t, "Authorize worker write", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("worker write under the chat's approval = %+v, want authorized without a card", got)
	}
}

// A key-material declaration asks; approval grants exactly the declared path.
func TestWriteRootAuthorizeAsksForKeyMaterial(t *testing.T) {
	floor := fspath.CanonicalPath(t.TempDir())
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{floor}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	proposed := filepath.Join(floor, "authorized_keys")
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize key material", err)
	if checkpoints.requested == nil {
		t.Fatal("key material must mint a card, not fail silently")
	}
	if !got.Raised || !got.Authorized || got.ProposedWriteRoot != pathgrant.Canonical(proposed) {
		t.Fatalf("approved key-material ask = %+v", got)
	}
}

func TestWriteRootWorkerApprovalStaysWithChildSession(t *testing.T) {
	floor := t.TempDir()
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{floor}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(nil) })
	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: brokerChats{worker: &api.Session{ID: "child", ParentSessionID: "parent", RootSessionID: "parent"}}, Checkpoints: checkpoints, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	_, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "child", ParentSessionID: "parent", ProposedWriteRoot: filepath.Join(floor, "authorized_keys"), ToolName: "command",
	})
	testutil.FailErr(t, "Authorize worker key material", err)
	if checkpoints.requested == nil || checkpoints.requested.SessionID != "child" {
		t.Fatalf("checkpoint session = %+v, want child session", checkpoints.requested)
	}
}

// Credential stores remain gated inside attached roots.
func TestWriteRootAuthorizeAsksForCredentialStoreInsideProjectRoot(t *testing.T) {
	projectDir := t.TempDir()
	store := filepath.Join(projectDir, ".netrc")
	confine.SetCredentialStorePathsSource(func() []string { return []string{store} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProjectDir: projectDir, ProposedWriteRoot: store, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize in-root credential store", err)
	if checkpoints.requested == nil {
		t.Fatal("an in-root credential store must still mint a card")
	}
	if !got.Raised || got.Authorized || !got.Denied {
		t.Fatalf("rejected in-root credential ask = %+v", got)
	}
}

func brokerOutsideDirectory(t *testing.T) string {
	t.Helper()
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "lookup user", err)
	// Outside system /tmp so Seatbelt/Landlock write rules do not implicitly allow writes.
	outsideBase, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-broker-") //nolint:usetesting // Must be outside machine temp.
	testutil.FailErr(t, "create outside dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(outsideBase) })
	outsideBase = pathgrant.Canonical(outsideBase)

	if outsideBase == "" || confine.DefaultWriteRootHolds(outsideBase) {
		t.Fatalf("fixture expected outside default write roots: %q", outsideBase)
	}
	return outsideBase
}

// Ancestor grants disclose and exclude protected paths.
func TestWriteRootAuthorizeAsksForStoreAncestorAndDisclosesProtected(t *testing.T) {
	base := brokerOutsideDirectory(t)
	store := filepath.Join(base, ".docker", "config.json")
	confine.SetCredentialStorePathsSource(func() []string { return []string{store} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	rt := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: checkpoints, Runtime: rt}

	proposed := filepath.Join(base, ".docker")
	got, authErr := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "Authorize store ancestor", authErr)
	if checkpoints.requested == nil {
		t.Fatalf("a store ancestor must ask, not fail silently; got=%+v", got)
	}
	if !got.Raised || !got.Authorized || got.ProposedWriteRoot != proposed {
		t.Fatalf("approved store-ancestor ask = %+v", got)
	}

	plan := checkpoints.requested.ApprovalPlan
	if plan == nil || len(plan.Subject.Targets) == 0 {
		t.Fatalf("card carries no target: %+v", checkpoints.requested)
	}
	// JSON projection converts the string slice to []any.
	var disclosed []string
	if raw, ok := plan.Subject.Targets[0].Details["protected_paths_within"].([]any); ok {
		for _, entry := range raw {
			if s, isString := entry.(string); isString {
				disclosed = append(disclosed, s)
			}
		}
	}
	if len(disclosed) != 1 || disclosed[0] != fspath.CanonicalPath(store) {
		t.Fatalf("protected_paths_within = %v, want the catalogued store %q", disclosed, store)
	}

	// The installed lease passes the granted lane.
	if err := confine.ValidateGrantedWriteRoots(rt.SessionWriteRoots("sess", ""), ""); err != nil {
		t.Fatalf("granted lease refused by the boundary: %v", err)
	}
}

// Control-plane writes are denied without a card or grant.
func TestWriteRootAuthorizeDeniesControlPlaneSilently(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "sess", ProposedWriteRoot: filepath.Join(cfg, "credential-vault.age"),
	})
	testutil.FailErr(t, "Authorize control plane", err)
	if got.Authorized || got.Raised {
		t.Fatalf("control-plane write must deny without a card: %+v", got)
	}
}

// A key-material read declaration asks; approval grants exactly that file.
func TestReadPathAuthorizeAsksForKeyMaterial(t *testing.T) {
	floor := fspath.CanonicalPath(t.TempDir())
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{floor}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(nil) })

	checkpoints := &cannedWriteRootCheckpoints{approve: true}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints,
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	proposed := filepath.Join(floor, "id_ed25519")
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: proposed, ToolName: "command",
	})
	testutil.FailErr(t, "AuthorizeRead key material", err)
	if checkpoints.requested == nil {
		t.Fatal("a key-material read must mint a card")
	}
	if !got.Raised || !got.Authorized || got.ProposedReadPath != pathgrant.Canonical(proposed) {
		t.Fatalf("approved key-material read = %+v", got)
	}
}

// An undenied path needs no read grant; the declaration authorizes as a no-op.
func TestReadPathAuthorizeNoopForOrdinaryPaths(t *testing.T) {
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: filepath.Join(t.TempDir(), "notes.txt"),
	})
	testutil.FailErr(t, "AuthorizeRead ordinary", err)
	if !got.Authorized || got.Raised {
		t.Fatalf("ordinary read declaration must authorize silently: %+v", got)
	}
}

// A folder of the person that is closed to programs asks, for itself, for what
// it holds and for a folder around it. The folders the call works in do not.
func TestReadPathAsksForAPersonalPlace(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	place, own := filepath.Join(home, "Documents"), filepath.Join(home, "Documents", "app")
	testutil.FailErr(t, "create folders", os.MkdirAll(own, 0o700))
	for path, asks := range map[string]bool{
		place: true, filepath.Join(place, "letter.txt"): true, home: true,
		own: false, filepath.Join(own, "main.go"): false, filepath.Join(home, "notes.txt"): false,
	} {
		checkpoints := &cannedWriteRootCheckpoints{approve: true}
		broker := &WriteRootCheckpointBroker{
			Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: checkpoints,
			Runtime: approvalstate.NewSandboxPathGrantRuntime(), ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
		}
		got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
			SessionID: "sess", ProposedReadPath: path, ToolName: "command", PersonalPlaces: []string{place},
			ControlPlaneScope: confine.ControlPlaneAccessScope{Roots: []string{own}},
		})
		testutil.FailErr(t, "authorize "+path, err)
		if got.Raised != asks || !got.Authorized {
			t.Errorf("%s: %+v, want asked %v", path, got, asks)
		}
	}
}

// Control-plane reads deny without a card or grant.
func TestReadPathAuthorizeDeniesControlPlaneSilently(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: unusedWriteRootCheckpoints{t: t},
		Runtime:     approvalstate.NewSandboxPathGrantRuntime(),
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "sess", ProposedReadPath: filepath.Join(cfg, "credential-vault.age"),
	})
	testutil.FailErr(t, "AuthorizeRead control plane", err)
	if got.Authorized || got.Raised {
		t.Fatalf("control-plane read must deny without a card: %+v", got)
	}
}

type cannedWriteRootCheckpoints struct {
	requested *hitl.CheckpointRequest
	approve   bool
}

func (c *cannedWriteRootCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.requested = &req
	return &hitl.CheckpointResponse{CheckpointID: "cp-1", Status: api.CheckpointStatusPending}, nil
}

func (c *cannedWriteRootCheckpoints) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	if c.approve {
		return &hitl.CheckpointResponse{
			CheckpointID: "cp-1", Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		}, nil
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-1", Status: api.CheckpointStatusRejected,
		Result: &hitl.DecisionResult{},
	}, nil
}

func (*cannedWriteRootCheckpoints) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}

func (*cannedWriteRootCheckpoints) HasPending(context.Context, string, api.CheckpointKind) (bool, error) {
	return false, nil
}

func (*cannedWriteRootCheckpoints) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (*cannedWriteRootCheckpoints) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (*cannedWriteRootCheckpoints) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (*cannedWriteRootCheckpoints) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (*cannedWriteRootCheckpoints) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (*cannedWriteRootCheckpoints) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

type unusedWriteRootCheckpoints struct{ t *testing.T }

func (u unusedWriteRootCheckpoints) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	u.t.Fatal("live write-root lease must not mint a card")
	return nil, nil
}
func (unusedWriteRootCheckpoints) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) HasPending(context.Context, string, api.CheckpointKind) (bool, error) {
	return false, nil
}

func (unusedWriteRootCheckpoints) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (unusedWriteRootCheckpoints) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (unusedWriteRootCheckpoints) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (unusedWriteRootCheckpoints) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (unusedWriteRootCheckpoints) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func (*cannedWriteRootCheckpoints) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (unusedWriteRootCheckpoints) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

// An approved read answers an ask rule only when its card named the rule, also
// when the person chose the folder around the file.
func TestAnApprovedReadAnswersOnlyTheRulesItsCardNamed(t *testing.T) {
	folder := pathgrant.Canonical(t.TempDir())
	path := filepath.Join(folder, "kept")
	for name, grant := range map[string]pathgrant.Path{
		"the file":   {Path: path, Access: pathgrant.AccessRead},
		"its folder": {Path: folder, Access: pathgrant.AccessRead, Tree: true},
	} {
		for _, named := range []bool{false, true} {
			granted := grant
			if named {
				granted.Rules = []string{"kept"}
			}
			rt := approvalstate.NewSandboxPathGrantRuntime()
			rt.SetPathGrantsSource(func(string, string) []pathgrant.Path { return []pathgrant.Path{granted} }, pathgrant.AccessRead)
			broker := &WriteRootCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: &cannedWriteRootCheckpoints{}, ReadRuntime: rt,
				Authority: settingstest.Gate(t, settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "kept", Effect: settings.ApprovalEffectAsk})}
			got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "chat", ProposedReadPath: path, ReadDenyPaths: []string{folder}})
			testutil.FailErr(t, "ask for the read", err)
			if got.Authorized != named || got.Raised == named {
				t.Errorf("a grant for %s, rule named %v: %+v", name, named, got)
			}
		}
	}
}

func TestReadPathApprovalCoversActionExclusions(t *testing.T) {
	for _, name := range []string{"cacert.pem", "credentials", "id_ed25519", "config.json"} {
		for _, approved := range []bool{false, true} {
			t.Run(name+"/approved="+fmt.Sprint(approved), func(t *testing.T) {
				root := fspath.CanonicalPath(t.TempDir())
				path := filepath.Join(root, name)
				checkpoints := &cannedWriteRootCheckpoints{approve: approved}
				approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
				testutil.FailErr(t, "NewApprovalStoreAt", err)
				ruleGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)
				readRT := approvalstate.NewSandboxPathGrantRuntime()
				readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
				broker := &WriteRootCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: checkpoints, ReadRuntime: readRT, Authority: ruleGate}
				ask := command.SandboxReadPathAsk{SessionID: "sess", ToolName: "command", ProposedReadPath: path, ReadDenyPaths: []string{root}}
				got, err := broker.AuthorizeRead(t.Context(), ask)
				testutil.FailErr(t, "review excluded read", err)
				if checkpoints.requested == nil || !got.Raised || got.Authorized != approved || got.Denied == approved {
					t.Fatalf("read decision=%+v card=%+v", got, checkpoints.requested)
				}
				option, ok := checkpoints.requested.ApprovalPlan.Option(checkpoints.requested.ApprovalPlan.RecommendedOptionID)
				if !ok {
					t.Fatalf("missing recommended option %q", checkpoints.requested.ApprovalPlan.RecommendedOptionID)
				}
				canonPath := pathgrant.Canonical(path)
				if len(option.Authority) != 1 || option.Authority[0].Kind != hitl.AuthorityGrant ||
					option.Authority[0].Grant == nil || option.Authority[0].Grant.Predicate.Path == nil ||
					option.Authority[0].Grant.Predicate.Path.Path != canonPath ||
					option.Authority[0].Grant.Predicate.Path.Access != pathgrant.AccessRead ||
					option.Authority[0].Grant.Predicate.Path.Tree {
					t.Fatalf("read approval authority=%+v", option.Authority)
				}
				if approved {
					// The API applies the selected option before completing a live checkpoint.
					delta := option.Authority[0]
					_, err := ruleGate.ApplyGrant(*delta.Grant)
					testutil.FailErr(t, "ApplyGrant read", err)
				}
				paths := broker.SessionReadPaths(t.Context(), "sess", "")
				if approved && !slices.Equal(paths, []string{canonPath}) || !approved && len(paths) != 0 {
					t.Fatalf("read grants=%v approved=%v", paths, approved)
				}
				if approved {
					checkpoints.requested = nil
					repeated, repeatErr := broker.AuthorizeRead(t.Context(), ask)
					testutil.FailErr(t, "reuse exact read grant", repeatErr)
					if !repeated.Authorized || checkpoints.requested != nil {
						t.Fatalf("exact grant was not reused: %+v", repeated)
					}
				}
			})
		}
	}
}

func TestReadPathApprovalUsesProtectedCatalogEntries(t *testing.T) {
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load sensitive path catalog", err)
	for _, name := range []string{"cacert.pem", "id_ed25519"} {
		t.Run(name, func(t *testing.T) {
			checkpoints := &cannedWriteRootCheckpoints{approve: true}
			broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: checkpoints, ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(), Locations: catalog}
			path := filepath.Join(t.TempDir(), name)
			got, authorizeErr := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "sess", ProposedReadPath: path})
			testutil.FailErr(t, "review catalogued read", authorizeErr)
			if !got.Raised || !got.Authorized || checkpoints.requested == nil {
				t.Fatalf("catalogued read=%+v", got)
			}
		})
	}
}

func TestReadPathOwnScratchNeedsNoApprovalEvenUnderConfiguredReadDeny(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	scratch := filepath.Join(cfg, "scratch", "own")
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: unusedWriteRootCheckpoints{t: t}, ReadRuntime: approvalstate.NewSandboxPathGrantRuntime()}
	for _, path := range []string{filepath.Join(scratch, "file"), filepath.Join(cfg, "scratch", "other", "file"), filepath.Join(cfg, "store.db")} {
		got, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: "own", ProposedReadPath: path, SessionScratchRoot: scratch, ReadDenyPaths: []string{cfg}})
		testutil.FailErr(t, "authorize session scratch", err)
		if got.Authorized != (path == filepath.Join(scratch, "file")) || got.Raised {
			t.Fatalf("path=%s result=%+v", path, got)
		}
	}
}

func (*cannedWriteRootCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (unusedWriteRootCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestWriteRootBrokerRefusesInvalidScratchContainingState(t *testing.T) {
	ancestor := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(ancestor, "state"))
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: "session", ProposedWriteRoot: ancestor, SessionScratchRoot: ancestor})
	testutil.FailErr(t, "refuse scratch ancestor without asking", err)
	if result.Authorized || result.Raised {
		t.Fatalf("invalid scratch acquired authority: %+v", result)
	}
}

func TestWriteRootBrokerRejectsInvalidAttachedAuthority(t *testing.T) {
	ancestor := t.TempDir()
	state := filepath.Join(ancestor, "state")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: approvalstate.NewSandboxPathGrantRuntime()}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: "session", ProjectDir: state, ProposedWriteRoot: t.TempDir()})
	var refusal *confine.WriteRootRefusalError
	if !errors.As(err, &refusal) || refusal.Code != confine.WriteRootCodeContainsState || result.Authorized || result.Raised {
		t.Fatalf("invalid attached authority reached approval: result=%+v error=%v", result, err)
	}
}

func TestWriteRootBrokerReviewsAncestorOfControlPlane(t *testing.T) {
	ancestor := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(ancestor, "state"))
	if refused, code := confine.GrantedWriteRootRefused(ancestor, ""); refused {
		t.Fatalf("the reviewed root was refused: %q", code)
	}
	// Under D4, an ancestor of the control plane is reviewed like any ordinary
	// folder (floors stay enforced inside it), not treated as a "broad" special case.
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	checkpoints := &cannedWriteRootCheckpoints{approve: false}
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: checkpoints, Runtime: runtime,
		Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	result, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "session", ProposedWriteRoot: ancestor, ToolName: "command",
	})
	testutil.FailErr(t, "review state ancestor", err)
	if checkpoints.requested == nil || result.Authorized || !result.Raised || !result.Denied {
		t.Fatalf("expected a declined review of the ancestor folder, got %+v", result)
	}
	if roots := runtime.SessionWriteRoots("session", ""); len(roots) != 0 {
		t.Fatalf("decline left session write roots %v", roots)
	}
}

// TestCrossGatePathAgreement verifies that settings lease, write-root runtime
// broker, native grantedpath + projectpaths gate, and confine boundary give the
// same verdict for the same grant and target — including the four probe rows
// from evidence §3 that previously disagreed, plus a pre-UA03 non-canonical
// stored grant.
func TestCrossGatePathAgreement(t *testing.T) {
	base := t.TempDir()
	realBase := pathgrant.Canonical(base)
	linkParent := t.TempDir()
	aliasBase := filepath.Join(linkParent, "alias")
	testutil.FailErr(t, "create alias symlink", os.Symlink(base, aliasBase))

	exchangeAlias := filepath.Join(aliasBase, "Exchange")
	exchangeCanon := filepath.Join(realBase, "Exchange")
	testutil.FailErr(t, "mkdir Exchange", os.MkdirAll(exchangeCanon, 0o755))

	fileInsideAlias := filepath.Join(exchangeAlias, "main.swift")
	fileInsideCanon := filepath.Join(exchangeCanon, "main.swift")
	fileCaseVariant := filepath.Join(realBase, "exchange", "MAIN.SWIFT")
	siblingOutside := filepath.Join(realBase, "Other", "file.txt")
	missingFolderAlias := filepath.Join(aliasBase, "NewDir")
	missingFileCanon := filepath.Join(realBase, "NewDir", "out.txt")

	folds := confine.FoldsCase(realBase)
	projectDir := t.TempDir()

	type row struct {
		name      string
		grantPath string
		tree      bool
		target    string
		want      bool
	}
	rows := []row{
		{
			name:      "folder grant covers file inside",
			grantPath: exchangeAlias,
			tree:      true,
			target:    fileInsideAlias,
			want:      true,
		},
		{
			name:      "folder grant via alias covers canonical folder",
			grantPath: exchangeAlias,
			tree:      true,
			target:    exchangeCanon,
			want:      true,
		},
		{
			name:      "canonical exact grant covers raw alias spelling",
			grantPath: exchangeCanon,
			tree:      false,
			target:    exchangeAlias,
			want:      true,
		},
		{
			name:      "folder grant covers case-variant file iff volume folds case",
			grantPath: exchangeAlias,
			tree:      true,
			target:    fileCaseVariant,
			want:      folds,
		},
		{
			name:      "missing folder grant via alias covers missing canonical descendant",
			grantPath: missingFolderAlias,
			tree:      true,
			target:    missingFileCanon,
			want:      true,
		},
		{
			name:      "folder grant does not cover sibling outside",
			grantPath: exchangeAlias,
			tree:      true,
			target:    siblingOutside,
			want:      false,
		},
		{
			name:      "exact file grant covers canonical file",
			grantPath: fileInsideAlias,
			tree:      false,
			target:    fileInsideCanon,
			want:      true,
		},
		{
			name:      "exact file grant covers case-variant file iff volume folds case",
			grantPath: fileInsideAlias,
			tree:      false,
			target:    fileCaseVariant,
			want:      folds,
		},
		{
			name:      "exact file grant does not cover sibling",
			grantPath: fileInsideAlias,
			tree:      false,
			target:    siblingOutside,
			want:      false,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			assertCrossGatePathAgreementRow(t, projectDir, tc.name, tc.grantPath, tc.tree, tc.target, tc.want)
		})
	}

	t.Run("pre-UA03 non-canonical stored durable grant still matches", func(t *testing.T) {
		yamlPath := filepath.Join(t.TempDir(), "approvals.yaml")
		legacyYAML := "grants:\n  - id: legacy-wr\n    scope: device\n    category: write_root\n    pattern: " + exchangeAlias + "\n    title: Allow write root\n    granted_by_person_id: " + testutil.HostOwner().ID + "\n"
		testutil.FailErr(t, "write legacy approvals.yaml", os.WriteFile(yamlPath, []byte(legacyYAML), 0o600))
		store, err := settings.NewApprovalStoreAt(yamlPath)
		testutil.FailErr(t, "NewApprovalStoreAt", err)

		ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		if !ruleGate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write_root",
				Args: map[string]any{"proposed_write_root": fileInsideCanon},
			},
			Scope: hitl.ActionScope{SessionID: "s1", ProjectID: "p1", ProjectDir: projectDir},
		}) {
			t.Fatalf("legacy non-canonical durable write_root grant %q failed to cover canonical target %q", exchangeAlias, fileInsideCanon)
		}
	})
}

func assertCrossGatePathAgreementRow(t *testing.T, projectDir, name, grantPath string, tree bool, target string, want bool) {
	t.Helper()
	const (
		sessionID = "sess-agree"
		projectID = "proj-agree"
	)

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	now := time.Now().UTC()

	var settingsVerdict bool
	currentActionVerdict := want
	if tree {
		_, err := ruleGate.ApplyGrant(hitl.ApprovalGrant{
			ID:            "g-wr",
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: sessionID,
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  grantPath,
				Path:     &pathgrant.Path{Path: grantPath, Access: pathgrant.AccessWrite, Tree: true},
			},
			GrantedAt: now,
		})
		testutil.FailErr(t, "ApplyGrant write_root", err)
		settingsVerdict = ruleGate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write_root",
				Args: map[string]any{"proposed_write_root": target},
			},
			Scope: hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})
	} else {
		_, err := ruleGate.ApplyGrant(hitl.ApprovalGrant{
			ID:            "g-path",
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: sessionID,
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  grantPath,
			},
			Witness:   hitl.BoundaryWitness(hitl.Contained{}),
			GrantedAt: now,
		})
		testutil.FailErr(t, "ApplyGrant exact path", err)
		settingsVerdict = ruleGate.GrantCovers(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool:  "write",
				Files: []string{target},
			},
			Scope: hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})

		// Verify current-action authority (file grant, write covering read) agrees on every exact-file row,
		// including case-variant spellings on case-folding volumes.
		caStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "ca.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt ca", err)
		caGate := settings.NewRuleApprovalGate(caStore, settingstest.EmptySources())
		approved := []pathgrant.Path{{Path: pathgrant.Canonical(grantPath), Access: pathgrant.AccessWrite, Tree: false}}
		caWriteRes, err := caGate.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{target}, ApprovedFileAccess: approved},
			Scope:      hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})
		testutil.FailErr(t, "Evaluate ca write", err)
		caReadRes, err := caGate.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{target}, ApprovedFileAccess: approved},
			Scope:      hitl.ActionScope{SessionID: sessionID, ProjectID: projectID, ProjectDir: projectDir},
		})
		testutil.FailErr(t, "Evaluate ca read", err)
		caWrite := !caWriteRes.Required()
		caRead := !caReadRes.Required()
		if caWrite != caRead {
			t.Fatalf("current-action write/read mismatch for %s: write=%v read=%v", name, caWrite, caRead)
		}
		currentActionVerdict = caWrite
	}

	gpRT := grantedpath.NewRuntime()
	gpRT.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
		if session != sessionID {
			return nil
		}
		return []pathgrant.Path{{Path: pathgrant.Canonical(grantPath), Access: pathgrant.AccessWrite, Tree: tree}}
	})
	_, gpVerdict := gpRT.Covers(sessionID, projectID, target, grantedpath.ModeWrite)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "root",
		},
		Files: tools.InvocationFiles{
			PathGrants: []pathgrant.Path{{Path: grantPath, Access: pathgrant.AccessWrite, Tree: tree}},
		},
	}
	_, ppErr := projectpaths.ResolveWrite(t.Context(), nil, tctx, target)
	nativeGateVerdict := ppErr == nil

	var boundaryVerdict bool
	if tree {
		boundaryVerdict = confine.PathWithinRoots(pathgrant.Canonical(target), []string{pathgrant.Canonical(grantPath)})
	} else {
		boundaryVerdict = confine.PathEqual(pathgrant.Canonical(target), pathgrant.Canonical(grantPath))
	}

	brokerVerdict := want
	if tree {
		wrRT := approvalstate.NewSandboxPathGrantRuntime()
		wrRT.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
			if session != sessionID {
				return nil
			}
			return []pathgrant.Path{{Path: pathgrant.Canonical(grantPath), Access: pathgrant.AccessWrite, Tree: true}}
		}, pathgrant.AccessWrite)
		broker := &WriteRootCheckpointBroker{
			Authority:   settings.BypassApprovalGate{},
			Store:       testutil.StandaloneChats{},
			Checkpoints: &cannedWriteRootCheckpoints{approve: false},
			Runtime:     wrRT,
		}
		res, err := broker.Authorize(context.Background(), command.SandboxWriteRootAsk{
			SessionID:         sessionID,
			ProjectID:         projectID,
			ProjectDir:        projectDir,
			ProposedWriteRoot: target,
		})
		testutil.FailErr(t, "WriteRootCheckpointBroker.Authorize", err)
		brokerVerdict = res.Authorized
	}

	if settingsVerdict != want || currentActionVerdict != want || gpVerdict != want || nativeGateVerdict != want || boundaryVerdict != want || brokerVerdict != want {
		t.Fatalf("gate disagreement for %s (want=%v): settings=%v current_action=%v grantedpath=%v projectpaths=%v boundary=%v broker=%v",
			name, want, settingsVerdict, currentActionVerdict, gpVerdict, nativeGateVerdict, boundaryVerdict, brokerVerdict)
	}
}

type captureApproveCheckpoints struct {
	hitl.CheckpointManager
	mu         sync.Mutex
	plans      []*hitl.ApprovalPlan
	gate       *settings.RuleApprovalGate
	selectRung hitl.ApprovalOptionRung
}

func (c *captureApproveCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.mu.Lock()
	c.plans = append(c.plans, req.ApprovalPlan)
	c.mu.Unlock()
	var chosen hitl.ApprovalOption
	for _, opt := range req.ApprovalPlan.Options {
		if opt.Disabled {
			continue
		}
		if c.selectRung == "" || opt.Rung == c.selectRung {
			chosen = opt
			break
		}
	}
	if chosen.ID == "" {
		chosen = req.ApprovalPlan.Options[0]
	}
	for _, delta := range chosen.Authority {
		if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil {
			return nil, fmt.Errorf("unexpected non-grant delta %q", delta.Kind)
		}
		g := *delta.Grant
		if !g.Granted() {
			g.GrantedByPersonID = testutil.HostOwner().ID
		}
		if _, err := c.gate.ApplyGrant(g); err != nil {
			return nil, err
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-i8-" + chosen.ID,
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *captureApproveCheckpoints) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *captureApproveCheckpoints) ApprovalReviewSuppressed(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (c *captureApproveCheckpoints) SessionApprovalDenied(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// TestI8EachBrokerInstallsExactlyOneGrantPerApproval verifies invariant I8:
// the write-root broker (chat and durable), the read-path broker, and native
// GrantedPathOffers each install exactly one grant per approval,
// ListGrants returns it once, runtimes observe it, and revoking leaves nothing.
func TestI8EachBrokerInstallsExactlyOneGrantPerApproval(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))

	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	grantedRT := grantedpath.NewRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	grantedRT.SetPathGrantsSource(ruleGate.PathGrants)

	t.Run("write_root_broker_chat_and_durable", func(t *testing.T) {
		verifyWriteRootBrokerOneGrant(t, ruleGate, writeRT, readRT)
	})

	t.Run("read_path_broker", func(t *testing.T) {
		verifyReadPathBrokerOneGrant(t, ruleGate, writeRT, readRT)
	})

	t.Run("native_granted_path_offers", func(t *testing.T) {
		outsideFile := pathgrant.Canonical(filepath.Join(t.TempDir(), "outside.txt"))
		testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("ok"), 0o600))
		chatID := "chat-gp"
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{outsideFile}},
			Scope:      hitl.ActionScope{ProjectID: "proj-i8", ProjectDir: t.TempDir(), SessionID: chatID},
		}
		offers, offerErr := settings.GrantedPathOffers(action, gate.FileTarget{Path: outsideFile, Mode: gate.ModeWrite, OutsideRoots: true}, &gate.Decision{Primary: api.GateOutsideRootsWrite}, nil)
		testutil.FailErr(t, "build approval offers", offerErr)
		if len(offers) == 0 {
			t.Fatal("expected native path offers")
		}
		for _, offer := range offers {
			if len(offer.Authority) != 1 || offer.Authority[0].Kind != hitl.AuthorityGrant {
				t.Fatalf("native offer %s authority = %+v, want single grant", offer.ID, offer.Authority)
			}
		}
		var chatOffer hitl.ApprovalGrantOffer
		for _, o := range offers {
			if o.Rung == hitl.ApprovalRungChat {
				chatOffer = o
				break
			}
		}
		_, err := ruleGate.ApplyGrant(*chatOffer.Authority[0].Grant)
		testutil.FailErr(t, "install native path grant", err)
		if _, ok := grantedRT.Covers(chatID, "proj-i8", outsideFile, grantedpath.ModeWrite); !ok {
			t.Fatal("grantedpath.Runtime did not observe gate path grant")
		}
		var matched []hitl.ApprovalGrant
		for _, g := range ruleGate.ListGrants(chatID) {
			if g.Predicate.Path != nil && g.Predicate.Path.Path == outsideFile {
				matched = append(matched, g)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("ListGrants returned %d grants for %s, want 1", len(matched), outsideFile)
		}
		_, err = ruleGate.RevokeGrant(matched[0].ID)
		testutil.FailErr(t, "RevokeGrant native", err)
		if _, ok := grantedRT.Covers(chatID, "proj-i8", outsideFile, grantedpath.ModeWrite); ok {
			t.Fatal("revoked native grant still covered by grantedpath.Runtime")
		}
	})

	t.Run("auto_grant_write_root_and_read_path", func(t *testing.T) {
		autoWriteDir := pathgrant.Canonical(filepath.Join(t.TempDir(), "auto-wr"))
		testutil.FailErr(t, "mkdir auto-wr", os.MkdirAll(autoWriteDir, 0o755))
		autoReadFile := pathgrant.Canonical(filepath.Join(t.TempDir(), "auto-read.key"))
		testutil.FailErr(t, "write auto-read", os.WriteFile(autoReadFile, []byte("secret"), 0o600))
		chatID := "chat-auto-i8"
		broker := &WriteRootCheckpointBroker{
			Store:             testutil.StandaloneChats{},
			Checkpoints:       unusedWriteRootCheckpoints{t: t},
			Runtime:           writeRT,
			ReadRuntime:       readRT,
			Authority:         ruleGate,
			ApprovalsDisabled: func(string) bool { return true },
		}

		// Write-root auto-grant installs one chat path grant in the gate.
		wRes, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: chatID, ProjectID: "proj-i8", ProjectDir: t.TempDir(),
			ToolCallID: "call-auto-wr", ProposedWriteRoot: autoWriteDir,
		})
		testutil.FailErr(t, "auto Authorize write_root", err)
		if !wRes.Authorized || wRes.Raised {
			t.Fatalf("auto write_root = %+v, want authorized without card", wRes)
		}
		var wMatched []hitl.ApprovalGrant
		for _, g := range ruleGate.ListGrants(chatID) {
			if g.Predicate.Path != nil && g.Predicate.Path.Path == autoWriteDir {
				wMatched = append(wMatched, g)
			}
		}
		if len(wMatched) != 1 {
			t.Fatalf("ListGrants returned %d auto write grants, want 1", len(wMatched))
		}
		if roots := writeRT.SessionWriteRoots(chatID, "proj-i8"); !slices.Contains(roots, autoWriteDir) {
			t.Fatalf("writeRT did not observe auto write grant: %v", roots)
		}
		found, err := ruleGate.RevokeGrant(wMatched[0].ID)
		testutil.FailErr(t, "RevokeGrant auto write", err)
		if !found || slices.Contains(writeRT.SessionWriteRoots(chatID, "proj-i8"), autoWriteDir) {
			t.Fatal("revoking auto write grant did not remove access")
		}

		// Read-path auto-grant installs one chat path grant in the gate.
		rRes, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
			SessionID: chatID, ProjectID: "proj-i8", ProjectDir: t.TempDir(),
			ToolCallID: "call-auto-rp", ProposedReadPath: autoReadFile, ReadDenyPaths: []string{autoReadFile},
		})
		testutil.FailErr(t, "auto AuthorizeRead", err)
		if !rRes.Authorized || rRes.Raised {
			t.Fatalf("auto read_path = %+v, want authorized without card", rRes)
		}
		var rMatched []hitl.ApprovalGrant
		for _, g := range ruleGate.ListGrants(chatID) {
			if g.Predicate.Path != nil && g.Predicate.Path.Path == autoReadFile {
				rMatched = append(rMatched, g)
			}
		}
		if len(rMatched) != 1 {
			t.Fatalf("ListGrants returned %d auto read grants, want 1", len(rMatched))
		}
		if reads := readRT.SessionWriteRoots(chatID, "proj-i8"); !slices.Contains(reads, autoReadFile) {
			t.Fatalf("readRT did not observe auto read grant: %v", reads)
		}
		found, err = ruleGate.RevokeGrant(rMatched[0].ID)
		testutil.FailErr(t, "RevokeGrant auto read", err)
		if !found || slices.Contains(readRT.SessionWriteRoots(chatID, "proj-i8"), autoReadFile) {
			t.Fatal("revoking auto read grant did not remove access")
		}
	})
}

func verifyWriteRootBrokerOneGrant(t *testing.T, ruleGate *settings.RuleApprovalGate, writeRT, readRT *approvalstate.SandboxPathGrantRuntime) {
	t.Helper()
	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungChat, hitl.ApprovalRungDevice} {
		t.Run(string(rung), func(t *testing.T) {
			targetDir := pathgrant.Canonical(filepath.Join(t.TempDir(), "wr-"+string(rung)))
			testutil.FailErr(t, "mkdir target", os.MkdirAll(targetDir, 0o755))
			chatID := "chat-wr-" + string(rung)
			chks := &captureApproveCheckpoints{gate: ruleGate, selectRung: rung}
			broker := &WriteRootCheckpointBroker{
				Store:       testutil.StandaloneChats{},
				Checkpoints: chks,
				Runtime:     writeRT,
				ReadRuntime: readRT,
				Authority:   ruleGate,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         chatID,
				ProjectID:         "proj-i8",
				ProjectDir:        t.TempDir(),
				ToolCallID:        "call-wr-" + string(rung),
				Command:           "touch x",
				ProposedWriteRoot: targetDir,
			})
			testutil.FailErr(t, "Authorize write_root", err)
			if !res.Authorized {
				t.Fatalf("write_root not authorized: %+v", res)
			}
			if len(chks.plans) != 1 {
				t.Fatalf("plans = %d, want 1", len(chks.plans))
			}
			for _, opt := range chks.plans[0].Options {
				if opt.Kind != hitl.ApprovalOptionLease {
					continue
				}
				if len(opt.Authority) != 1 {
					t.Fatalf("option %s (%s) installed %d deltas, want 1: %+v", opt.ID, opt.Rung, len(opt.Authority), opt.Authority)
				}
				if opt.Authority[0].Kind != hitl.AuthorityGrant {
					t.Fatalf("option %s delta kind = %s, want grant", opt.ID, opt.Authority[0].Kind)
				}
				if opt.Authority[0].Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || opt.Authority[0].Grant.Predicate.Path == nil {
					t.Fatalf("option %s missing path predicate: %+v", opt.ID, opt.Authority[0].Grant.Predicate)
				}
			}
			var matched []hitl.ApprovalGrant
			for _, g := range ruleGate.ListGrants(chatID) {
				if g.Predicate.Path != nil && g.Predicate.Path.Path == targetDir {
					matched = append(matched, g)
				}
			}
			if len(matched) != 1 {
				t.Fatalf("ListGrants returned %d grants for %s, want 1: %+v", len(matched), targetDir, matched)
			}
			if roots := writeRT.SessionWriteRoots(chatID, "proj-i8"); len(roots) == 0 {
				t.Fatalf("SandboxPathGrantRuntime did not observe gate write grant for %s", targetDir)
			}
			found, err := ruleGate.RevokeGrant(matched[0].ID)
			testutil.FailErr(t, "RevokeGrant", err)
			if !found {
				t.Fatal("RevokeGrant returned found=false")
			}
			for _, r := range writeRT.SessionWriteRoots(chatID, "proj-i8") {
				if r == targetDir {
					t.Fatalf("revoked write grant %s still present in SessionWriteRoots", targetDir)
				}
			}
		})
	}
}

func verifyReadPathBrokerOneGrant(t *testing.T, ruleGate *settings.RuleApprovalGate, writeRT, readRT *approvalstate.SandboxPathGrantRuntime) {
	t.Helper()
	protected := pathgrant.Canonical(filepath.Join(t.TempDir(), "protected.key"))
	testutil.FailErr(t, "write protected", os.WriteFile(protected, []byte("secret"), 0o600))
	chatID := "chat-rp"
	chks := &captureApproveCheckpoints{gate: ruleGate, selectRung: hitl.ApprovalRungChat}
	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: chks,
		Runtime:     writeRT,
		ReadRuntime: readRT,
		Authority:   ruleGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	res, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID:        chatID,
		ProjectID:        "proj-i8",
		ProjectDir:       t.TempDir(),
		ToolCallID:       "call-rp",
		Command:          "cat " + protected,
		ProposedReadPath: protected,
		ReadDenyPaths:    []string{protected},
	})
	testutil.FailErr(t, "AuthorizeRead", err)
	if !res.Authorized {
		t.Fatalf("read_path not authorized: %+v", res)
	}
	if len(chks.plans) != 1 {
		t.Fatalf("plans = %d, want 1", len(chks.plans))
	}
	for _, opt := range chks.plans[0].Options {
		if opt.Kind == hitl.ApprovalOptionCurrentAction {
			continue
		}
		if len(opt.Authority) != 1 || opt.Authority[0].Kind != hitl.AuthorityGrant {
			t.Fatalf("read_path option %s authority = %+v, want single grant", opt.ID, opt.Authority)
		}
	}
	var matched []hitl.ApprovalGrant
	for _, g := range ruleGate.ListGrants(chatID) {
		if g.Predicate.Path != nil && g.Predicate.Path.Path == protected {
			matched = append(matched, g)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("ListGrants returned %d grants for %s, want 1", len(matched), protected)
	}
	if reads := readRT.SessionWriteRoots(chatID, "proj-i8"); len(reads) != 1 || reads[0] != protected {
		t.Fatalf("ReadRuntime did not observe gate read grant: %v", reads)
	}
	_, err = ruleGate.RevokeGrant(matched[0].ID)
	testutil.FailErr(t, "RevokeGrant read", err)
	if reads := readRT.SessionWriteRoots(chatID, "proj-i8"); len(reads) != 0 {
		t.Fatalf("revoked read grant still present: %v", reads)
	}
}

// TestSandboxPathGrantsReachConfinementLive verifies Decision 010 Item 5 live
// through ActionConfineRequest + ConfinementFor on both Linux and macOS:
// (a) a read under a chat read folder grant is allowed (sibling denied);
// (b) a project-duration path grant from approvals.yaml reaches the sandbox
// for that project, and not for another project;
// (c) an exact write grant reaches only its protected file.
func TestSandboxPathGrantsReachConfinementLive(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("live confinement requires darwin or linux")
	}
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	testutil.RequireConfinement(t, confine.Available())
	python := "/usr/bin/python3"
	if _, err := os.Stat(python); err != nil {
		python, err = exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 is required for live confinement probe")
		}
	}
	_, _ = exec.Command(python, "-c", "pass").CombinedOutput()
	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)

	outsideBase := brokerOutsideDirectory(t)

	projectDir := pathgrant.Canonical(t.TempDir())
	denyRoot := filepath.Join(outsideBase, "denied-reads")
	grantedReadDir := filepath.Join(denyRoot, "allowed-folder")
	siblingReadDir := filepath.Join(denyRoot, "denied-sibling")
	testutil.FailErr(t, "mkdir read dirs", os.MkdirAll(grantedReadDir, 0o755))
	testutil.FailErr(t, "mkdir sibling dir", os.MkdirAll(siblingReadDir, 0o755))
	allowedReadFile := filepath.Join(grantedReadDir, "inside.txt")
	deniedReadFile := filepath.Join(siblingReadDir, "secret.txt")
	testutil.FailErr(t, "write inside", os.WriteFile(allowedReadFile, []byte("folder-read-ok"), 0o600))
	testutil.FailErr(t, "write sibling", os.WriteFile(deniedReadFile, []byte("sibling-secret"), 0o600))

	projWriteDir := filepath.Join(outsideBase, "proj-durable-write")
	testutil.FailErr(t, "mkdir proj write", os.MkdirAll(projWriteDir, 0o755))

	// Seed a project-duration path grant in approvals.yaml for proj-A only.
	expires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	approvalsYAML := fmt.Sprintf(`grants:
  - id: grant_proj_a_write
    scope: project
    project_id: proj-A
    category: path
    pattern: %q
    title: Allow for this project
    coverage: writes within %s
    expires_at: %s
    expires_when: in 7 days or when revoked
    reask_when: project changes
    granted_by_person_id: %s
    path:
      path: %q
      access: write
      tree: true
`, projWriteDir, projWriteDir, expires, testutil.HostOwner().ID, projWriteDir)
	yamlPath := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(yamlPath, []byte(approvalsYAML), 0o600))
	approvalStore, err := settings.NewApprovalStoreAt(yamlPath)
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	ruleGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)

	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)

	// Install a chat read folder grant into the gate.
	_, err = ruleGate.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_chat_read_folder", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-live",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath, Pattern: grantedReadDir,
			Path: &pathgrant.Path{Path: grantedReadDir, Access: pathgrant.AccessRead, Tree: true},
		},
		Title: hitl.TitleAllowForThisChat, Coverage: "reading `" + grantedReadDir + "`",
		GrantedAt: time.Now().UTC(), ExpiresWhen: hitl.ExpiresWhenChatDeleted,
		ReaskWhen: "different folder", Source: "checkpoint",
	})
	testutil.FailErr(t, "ApplyGrant chat read folder", err)

	protectedDir := filepath.Join(outsideBase, "protected-writes")
	exactOrdinaryDir := filepath.Join(outsideBase, "exact-ordinary")
	testutil.FailErr(t, "create protected write fixture", os.Mkdir(protectedDir, 0o700))
	testutil.FailErr(t, "create ordinary exact fixture", os.Mkdir(exactOrdinaryDir, 0o700))
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{protectedDir}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(nil) })
	approvedExact := filepath.Join(protectedDir, "approved.txt")
	siblingExact := filepath.Join(protectedDir, "sibling.txt")
	for _, path := range []string{approvedExact, siblingExact} {
		testutil.FailErr(t, "create protected write target", os.WriteFile(path, []byte("fixture"), 0o600))
	}
	grantAction := hitl.ProposedAction{Scope: hitl.ActionScope{SessionID: "chat-live", ProjectID: "proj-A", ProjectDir: projectDir}}
	for _, path := range []string{approvedExact, exactOrdinaryDir} {
		_, err := ruleGate.ApplyGrant(autoPathChatGrant(grantAction, path, pathgrant.AccessWrite, false))
		testutil.FailErr(t, "install exact write grant", err)
	}

	runProbe := func(t *testing.T, sessionID, projectID, script, target string) ([]byte, error) {
		t.Helper()
		req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
			ProjectID:         projectID,
			Roots:             []string{projectDir},
			OverlayWriteRoots: writeRT.SessionWriteRoots(sessionID, projectID),
			PathGrants:        ruleGate.PathGrants(sessionID, projectID),
			OverlayReadPaths:  readRT.SessionWriteRoots(sessionID, projectID),
			ReadDenyPaths:     []string{denyRoot},
		})
		c, ok := confine.ConfinementFor(req, "launch")
		if !ok || c == nil {
			t.Fatalf("ConfinementFor(%s) unavailable", projectID)
		}
		cmd, cleanup, err := confinetest.Command(context.Background(), self, python, []string{"-", target}, *c)
		testutil.FailErr(t, "build confined command", err)
		cmd.Stdin = strings.NewReader(script)
		out, runErr := cmd.CombinedOutput()
		cleanup()
		return out, runErr
	}

	const (
		readScript  = "import sys\nprint(open(sys.argv[1]).read(), end='')\n"
		writeScript = "import sys\nopen(sys.argv[1], 'w').write('ok')\n"
	)

	// (a) Chat read folder grant allows reading inside the folder, denies sibling.
	out, err := runProbe(t, "chat-live", "proj-A", readScript, allowedReadFile)
	if err != nil || string(out) != "folder-read-ok" {
		t.Fatalf("read under chat read folder grant failed: err=%v out=%q", err, out)
	}
	if out, err := runProbe(t, "chat-live", "proj-A", readScript, deniedReadFile); err == nil {
		t.Fatalf("sibling under ReadDenyPaths unexpectedly readable: out=%q", out)
	}

	// (b) Project-duration grant from approvals.yaml reaches sandbox for proj-A, not proj-B.
	targetA := filepath.Join(projWriteDir, "from-proj-a.txt")
	if out, err := runProbe(t, "chat-live", "proj-A", writeScript, targetA); err != nil {
		t.Fatalf("proj-A durable path grant did not reach sandbox: err=%v out=%q", err, out)
	}
	targetB := filepath.Join(projWriteDir, "from-proj-b.txt")
	if out, err := runProbe(t, "chat-live", "proj-B", writeScript, targetB); err == nil {
		t.Fatalf("proj-A durable path grant leaked to proj-B sandbox: out=%q", out)
	}
	if out, err := runProbe(t, "chat-live", "proj-A", writeScript, approvedExact); err != nil {
		t.Fatalf("exact protected write grant did not reach sandbox: err=%v out=%q", err, out)
	}
	for _, path := range []string{siblingExact, filepath.Join(exactOrdinaryDir, "outside-exact-target.txt")} {
		if out, err := runProbe(t, "chat-live", "proj-A", writeScript, path); err == nil {
			t.Fatalf("exact write grant crossed its target at %q: out=%q", path, out)
		}
	}

}

func TestCapabilityRequestPreservesSpellingAndBrokerMatchesCanonical(t *testing.T) {
	base := t.TempDir()
	linkParent := t.TempDir()
	aliasDir := filepath.Join(linkParent, "alias")
	testutil.FailErr(t, "create alias symlink", os.Symlink(base, aliasDir))

	cases := []struct {
		name      string
		requested string
	}{
		{name: "symlinked prefix", requested: filepath.Join(aliasDir, "work")},
	}
	if runtime.GOOS == "darwin" {
		cases = append(cases, struct {
			name      string
			requested string
		}{name: "macOS /tmp spelling", requested: "/tmp/pw-ua01-spelling-check"})
	}

	projectDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
				"capability_request": map[string]any{"write_root": tc.requested},
			})
			if reject != nil {
				t.Fatalf("ParseCapabilityRequest(%q) rejected: %+v", tc.requested, reject)
			}
			if len(parsed.WriteRoots) != 1 || parsed.WriteRoots[0] != filepath.Clean(tc.requested) {
				t.Fatalf("ParseCapabilityRequest altered requested spelling: got %v, want [%q]", parsed.WriteRoots, filepath.Clean(tc.requested))
			}

			canonical := pathgrant.Canonical(tc.requested)
			if canonical == "" {
				t.Fatalf("Canonical(%q) returned empty", tc.requested)
			}
			rt := approvalstate.NewSandboxPathGrantRuntime()
			rt.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
				if session != "sess-spell" {
					return nil
				}
				return []pathgrant.Path{{Path: canonical, Access: pathgrant.AccessWrite, Tree: true}}
			}, pathgrant.AccessWrite)
			broker := &WriteRootCheckpointBroker{
				Authority:   settings.BypassApprovalGate{},
				Store:       testutil.StandaloneChats{},
				Checkpoints: unusedWriteRootCheckpoints{t: t},
				Runtime:     rt,
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         "sess-spell",
				ProjectID:         "proj-spell",
				ProjectDir:        projectDir,
				ProposedWriteRoot: parsed.WriteRoots[0],
			})
			testutil.FailErr(t, "Authorize with requested spelling", err)
			if !res.Authorized || res.ProposedWriteRoot != canonical {
				t.Fatalf("Authorize(%q) = %+v, want Authorized=true ProposedWriteRoot=%q", parsed.WriteRoots[0], res, canonical)
			}
		})
	}
}

type chatGrantRecorder struct {
	hitl.CheckpointManager
	sources []string
}

func (r *chatGrantRecorder) RecordChatGrant(_ context.Context, sourceID string, _ hitl.ApprovalGrant) error {
	r.sources = append(r.sources, sourceID)
	return nil
}

func TestAutoChatGrantRecordsItsSourceCall(t *testing.T) {
	recorder := &chatGrantRecorder{}
	b := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Checkpoints: recorder}
	b.persistAutoChatGrant(context.Background(), " call_1 ", hitl.ApprovalGrant{ID: "g"})
	b.persistAutoChatGrant(context.Background(), "", hitl.ApprovalGrant{ID: "g"})
	if len(recorder.sources) != 2 || recorder.sources[0] != "auto:call_1" || recorder.sources[1] != "auto" {
		t.Fatalf("recorded sources = %v, want [auto:call_1 auto]", recorder.sources)
	}
	(*WriteRootCheckpointBroker)(nil).persistAutoChatGrant(context.Background(), "x", hitl.ApprovalGrant{})
	(&WriteRootCheckpointBroker{}).persistAutoChatGrant(context.Background(), "x", hitl.ApprovalGrant{})
}

func TestSessionGrantListsWithoutRuntimesAreEmpty(t *testing.T) {
	ctx := context.Background()
	for _, b := range []*WriteRootCheckpointBroker{nil, {}} {
		if b.SessionWriteRoots(ctx, "s", "") != nil ||
			b.SessionReadPaths(ctx, "s", "") != nil {
			t.Fatalf("broker %v returned grants without a runtime", b)
		}
	}
	if got := (&WriteRootCheckpointBroker{}).sessionProjectID(ctx, "root"); got != "" {
		t.Fatalf("sessionProjectID without a store = %q", got)
	}
}

// recordingChatGrantCheckpoints records chat grants persisted outside a card.
type recordingChatGrantCheckpoints struct {
	unusedWriteRootCheckpoints
	sources []string
	grants  []hitl.ApprovalGrant
}

func (c *recordingChatGrantCheckpoints) RecordChatGrant(_ context.Context, source string, grant hitl.ApprovalGrant) error {
	c.sources = append(c.sources, source)
	c.grants = append(c.grants, grant)
	return nil
}

// With approvals off, a write root and a protected read become persisted chat
// grants that the broker's session and project lookups then report.
func TestApprovalsOffPathRequestsBecomePersistedChatGrants(t *testing.T) {
	store := storetest.New(t, testdbseed.DefaultProjectID)
	chat, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	authority := settings.NewRuleApprovalGate(approvals, settingstest.EmptySources())
	ruleGate := authority.(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	checkpoints := &recordingChatGrantCheckpoints{unusedWriteRootCheckpoints: unusedWriteRootCheckpoints{t: t}}
	broker := &WriteRootCheckpointBroker{
		Checkpoints: checkpoints, Store: store.Sessions, Runtime: writeRT, ReadRuntime: readRT, Authority: authority,
		ApprovalsDisabled: func(string) bool { return true },
	}

	outside := fspath.CanonicalPath(t.TempDir())
	writeRoot := filepath.Join(outside, "build")
	testutil.FailErr(t, "create write root", os.Mkdir(writeRoot, 0o755))
	readFile := filepath.Join(outside, "notes.txt")
	testutil.FailErr(t, "write read target", os.WriteFile(readFile, []byte("notes"), 0o600))

	wrote, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{SessionID: chat.ID, ToolCallID: "call-write", ProposedWriteRoot: writeRoot})
	testutil.FailErr(t, "Authorize write", err)
	read, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{SessionID: chat.ID, ToolCallID: "call-read", ProposedReadPath: readFile, ReadDenyPaths: []string{readFile}})
	testutil.FailErr(t, "AuthorizeRead", err)
	if !wrote.Authorized || wrote.Raised || !read.Authorized || read.Raised {
		t.Fatalf("approvals off must authorize without a card: write=%+v read=%+v", wrote, read)
	}
	if !slices.Equal(checkpoints.sources, []string{"auto:call-write", "auto:call-read"}) {
		t.Fatalf("persisted grant sources = %v", checkpoints.sources)
	}
	for _, grant := range checkpoints.grants {
		if grant.Source != "auto" || grant.Scope != hitl.ApprovalGrantScopeChat || grant.ChatSessionID != chat.ID {
			t.Fatalf("persisted grant = %+v, want an auto chat grant for %s", grant, chat.ID)
		}
	}

	ctx := t.Context()
	if got := broker.SessionWriteRoots(ctx, chat.ID, ""); !slices.Contains(got, pathgrant.Canonical(writeRoot)) {
		t.Fatalf("SessionWriteRoots = %v, want %s", got, writeRoot)
	}
	if got := broker.SessionReadPaths(ctx, chat.ID, ""); !slices.Contains(got, pathgrant.Canonical(readFile)) {
		t.Fatalf("SessionReadPaths = %v, want %s", got, readFile)
	}
}

// A call's own folders need no approval, wherever the host keeps them; what is
// protected inside them still does.
func TestACallsOwnFoldersNeedNoApproval(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", pathgrant.Canonical(t.TempDir()))
	branches := confine.WorkerReadDenyRoots(true)[0]
	branch := filepath.Join(branches, "own")
	testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0o700))
	project := pathgrant.Canonical(t.TempDir())
	rt := approvalstate.NewSandboxPathGrantRuntime()
	rt.SetPathGrantsSource(func(string, string) []pathgrant.Path { return nil }, pathgrant.AccessWrite)
	broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: unusedWriteRootCheckpoints{t: t}, Runtime: rt, ReadRuntime: rt}
	scope := confine.ControlPlaneAccessScope{Roots: []string{branch}}

	written, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
		SessionID: "worker", ProjectDir: project, ProposedWriteRoot: filepath.Join(branch, "out"), ControlPlaneScope: scope,
	})
	testutil.FailErr(t, "write in the call's own folder", err)
	if !written.Authorized || written.Raised {
		t.Fatalf("own folder asked for a write: %+v", written)
	}
	read, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID: "worker", ProjectDir: project, ProposedReadPath: filepath.Join(branch, "board.js"),
		ReadDenyPaths: []string{branches}, ControlPlaneScope: scope,
	})
	testutil.FailErr(t, "read in the call's own folder", err)
	if !read.Authorized || read.Raised {
		t.Fatalf("own folder asked for a read: %+v", read)
	}
}

// What a person protected or ruled on stays so inside the call's own folders.
func TestAPersonsProtectionHoldsInTheCallsOwnFolders(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", pathgrant.Canonical(t.TempDir()))
	branches := confine.WorkerReadDenyRoots(true)[0]
	branch := filepath.Join(branches, "own")
	project := pathgrant.Canonical(t.TempDir())
	rt := approvalstate.NewSandboxPathGrantRuntime()
	rt.SetPathGrantsSource(func(string, string) []pathgrant.Path { return nil }, pathgrant.AccessWrite)
	broker := &WriteRootCheckpointBroker{}
	guarded := filepath.Join(branch, "private")
	for name, tc := range map[string]struct{ path, denied string }{
		"another worker's folder":     {filepath.Join(branches, "other", "a"), branches},
		"a guarded folder of its own": {filepath.Join(guarded, "a"), guarded},
		"its guarded folder":          {filepath.Join(branch, "a"), branch},
		"a guarded folder around it":  {filepath.Join(branch, "a"), filepath.Dir(branches)},
	} {
		if !broker.readPathNeedsApproval(tc.path, []string{tc.denied}, []string{branch}) {
			t.Errorf("%s needs no approval", name)
		}
	}

	own := pathgrant.Canonical(t.TempDir())
	for effect, asked := range map[settings.ApprovalEffect]bool{settings.ApprovalEffectDeny: false, settings.ApprovalEffectAsk: true} {
		ruled := &WriteRootCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: &cannedWriteRootCheckpoints{}, Runtime: rt, ReadRuntime: rt,
			Authority: settingstest.Gate(t, settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: own, Effect: effect})}
		got, err := ruled.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "chat", ProjectDir: project, ProposedWriteRoot: filepath.Join(own, "out"),
			ControlPlaneScope: confine.ControlPlaneAccessScope{Roots: []string{own}},
		})
		testutil.FailErr(t, "write under a rule of the person", err)
		if got.Authorized || got.Raised != asked {
			t.Errorf("rule %s in an own folder: %+v", effect, got)
		}
	}
}

// A rule and a protected location hold in every folder a call may write
// without asking, and only an approval whose card named them answers them. The
// card of a folder names a protected location inside it, but no rule, and no card
// names a rule that the person adds later.
func TestProtectionHoldsBeforeEveryFolderThatNeedsNoApproval(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", pathgrant.Canonical(t.TempDir()))
	project, scratch, granted, own := pathgrant.Canonical(t.TempDir()), pathgrant.Canonical(t.TempDir()), pathgrant.Canonical(t.TempDir()), pathgrant.Canonical(t.TempDir())
	overlay := t.TempDir()
	places := map[string]string{"project": project, "scratch": scratch, "granted": granted, "own": own}
	var protected strings.Builder
	protected.WriteString("version: 1\nlocations:\n  - id: example-protected\n    title: Protected by the person\n    mode: write\n    protected: true\n    paths:\n")
	for _, folder := range places {
		fmt.Fprintf(&protected, "      - %q\n", filepath.Join(folder, "kept"))
	}
	testutil.FailErr(t, "write the protected location", os.WriteFile(filepath.Join(overlay, "protected.yaml"), []byte(protected.String()), 0o600))
	locations, err := sensitivepath.Load(sensitivepath.Dir(overlay))
	testutil.FailErr(t, "load the protected location", err)
	rule := func(effect settings.ApprovalEffect, patterns ...string) hitl.ApprovalGate {
		var rules []settings.ApprovalRule
		for _, pattern := range patterns {
			rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: pattern, Effect: effect})
		}
		return settingstest.Gate(t, rules...)
	}
	guards := map[string]struct {
		set   func(*WriteRootCheckpointBroker)
		holds bool
		asks  bool
		named bool
		newer bool
	}{
		"nothing":            {set: func(*WriteRootCheckpointBroker) {}},
		"a deny rule":        {set: func(b *WriteRootCheckpointBroker) { b.Authority = rule(settings.ApprovalEffectDeny, "kept") }, holds: true},
		"an ask rule":        {set: func(b *WriteRootCheckpointBroker) { b.Authority = rule(settings.ApprovalEffectAsk, "kept") }, holds: true, asks: true},
		"a newer rule":       {set: func(b *WriteRootCheckpointBroker) { b.Authority = rule(settings.ApprovalEffectAsk, "kept", "out") }, holds: true, asks: true, newer: true},
		"a protected folder": {set: func(b *WriteRootCheckpointBroker) { b.Locations = locations }, holds: true, asks: true, named: true},
	}
	for place, folder := range places {
		path := filepath.Join(folder, "kept", "out")
		for name, guard := range guards {
			for _, approved := range []bool{false, true} {
				grants := []pathgrant.Path{{Path: granted, Access: pathgrant.AccessWrite, Tree: true}}
				if approved {
					grants = append(grants, pathgrant.Path{Path: filepath.Join(folder, "kept"), Access: pathgrant.AccessWrite, Tree: true, Rules: []string{"kept"}})
				}
				rt := approvalstate.NewSandboxPathGrantRuntime()
				rt.SetPathGrantsSource(func(string, string) []pathgrant.Path { return grants }, pathgrant.AccessWrite)
				broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: &cannedWriteRootCheckpoints{}, Runtime: rt, ReadRuntime: rt}
				guard.set(broker)
				got, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
					SessionID: "chat", ProjectDir: project, SessionScratchRoot: scratch, ProposedWriteRoot: path,
					ControlPlaneScope: confine.ControlPlaneAccessScope{Roots: []string{own}},
				})
				testutil.FailErr(t, "authorize", err)
				answered := approved && !guard.newer || guard.named && place == "granted"
				open := !guard.holds || guard.asks && answered
				if got.Authorized != open || got.Raised != (guard.asks && !answered) {
					t.Errorf("%s in the %s folder, approved %v: %+v", name, place, approved, got)
				}
			}
		}
	}
}

type allowOncePathCheckpoints struct {
	hitl.CheckpointManager
}

func (allowOncePathCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (allowOncePathCheckpoints) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-once",
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "path_access_once"},
	}, nil
}

func (allowOncePathCheckpoints) PollCheckpoint(_ context.Context, _ string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "cp-once",
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "path_access_once"},
	}, nil
}

func TestAuthorizeReadAllowOnceOnFolderReturnsTreeReadAccess(t *testing.T) {
	dir := pathgrant.Canonical(t.TempDir())
	fileInside := filepath.Join(dir, "inside.txt")
	testutil.FailErr(t, "write file inside folder", os.WriteFile(fileInside, []byte("ok"), 0o600))

	ruleGate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	broker := &WriteRootCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: allowOncePathCheckpoints{},
		Runtime:     writeRT,
		ReadRuntime: readRT,
		Authority:   ruleGate,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	res, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
		SessionID:        "chat-once",
		ProjectID:        "proj-once",
		ProjectDir:       t.TempDir(),
		ToolCallID:       "call-once",
		Command:          "ls " + dir,
		ProposedReadPath: dir,
		ReadDenyPaths:    []string{dir},
	})
	testutil.FailErr(t, "AuthorizeRead allow once", err)
	if !res.Authorized {
		t.Fatalf("read_path not authorized: %+v", res)
	}
	if res.Access == nil || !pathgrant.CoversCanonicalTarget(*res.Access, fileInside, pathgrant.AccessRead) {
		t.Fatalf("Access = %+v, want tree read grant covering %q", res.Access, fileInside)
	}
}
