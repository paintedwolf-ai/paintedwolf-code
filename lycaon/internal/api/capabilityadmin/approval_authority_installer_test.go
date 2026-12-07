package capabilityadmin

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func grantedPathOption(t *testing.T, path string, write bool) hitl.ApprovalOption {
	t.Helper()
	access := pathgrant.AccessRead
	if write {
		access = pathgrant.AccessWrite
	}
	return grantedPathOptionAccess(t, pathgrant.Path{Path: path, Access: access})
}

func newPathGateFixture(t *testing.T) (*settings.RuleApprovalGate, *grantedpath.Runtime, *approvalstate.SandboxPathGrantRuntime) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(gate.PathGrants)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(gate.PathGrants, pathgrant.AccessWrite)
	return gate, rt, writeRT
}

func grantedPathOptionAccess(t *testing.T, access pathgrant.Path) hitl.ApprovalOption {
	t.Helper()
	expires := time.Now().UTC().Add(time.Hour)
	grant := hitl.ApprovalGrant{
		ID: "grant_fs", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: "path", Pattern: access.Path, Path: &access},
		ExpiresAt: &expires,
	}
	return hitl.ApprovalOption{
		ID: grant.ID, Kind: hitl.ApprovalOptionLease, Scope: grant.Scope,
		DecisionAction: hitl.ApprovalOptionApprove,
		Authority: []hitl.ApprovalAuthorityDelta{{
			Kind: hitl.AuthorityGenericGrant, Grant: &grant,
		}},
	}
}

func TestApprovalRecoveryRevokesOnlyItsOwnedGrant(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{
		ID: "grant_device", Scope: hitl.ApprovalGrantScopeDevice,
		Predicate: hitl.ApprovalGrantPredicate{Category: string(settings.ApprovalCategoryHost), Pattern: "example.test"},
		Title:     "Allow host", Coverage: "example.test", GrantedAt: time.Now().UTC(),
		ExpiresWhen: "when revoked", ReaskWhen: "host changes",
		GrantedByPersonID: "person-1",
	}
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGenericGrant, Grant: &grant}}}

	_, err = s.InstallApprovalOption(t.Context(), "checkpoint-new", option)
	testutil.FailErr(t, "InstallApprovalOption", err)
	testutil.FailErr(t, "foreign rollback", s.RollbackApprovalOption(t.Context(), "checkpoint-old", option))
	if len(gate.ListGrants("")) != 1 {
		t.Fatal("foreign recovery operation revoked active grant")
	}
	testutil.FailErr(t, "installing rollback", s.RollbackApprovalOption(t.Context(), "checkpoint-new", option))
	if len(gate.ListGrants("")) != 0 {
		t.Fatal("installing recovery operation left its grant installed")
	}
}

func TestApprovalRecoveryRevokesOnlyItsInstalledAskQuiet(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	const chatID = "chat-1"
	const key = "authority_misuse:pack/rule"
	quietID := hitl.QuietRecordID(chatID, key, 0)
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityAskQuiet, ChatSessionID: chatID,
		AskQuiet: &hitl.AskQuietDelta{ID: quietID, Key: key, Label: "pack / rule"},
	}}}

	_, err = s.InstallApprovalOption(t.Context(), "checkpoint-new", option)
	testutil.FailErr(t, "InstallApprovalOption", err)
	testutil.FailErr(t, "foreign rollback", s.RollbackApprovalOption(t.Context(), "checkpoint-old", option))
	if _, ok := gate.AskQuietLive(chatID, key); !ok {
		t.Fatal("foreign recovery operation revoked active ask quiet")
	}
	testutil.FailErr(t, "installing rollback", s.RollbackApprovalOption(t.Context(), "checkpoint-new", option))
	if _, ok := gate.AskQuietLive(chatID, key); ok {
		t.Fatal("installing recovery operation left its ask quiet installed")
	}
}

func TestTaskApprovalDoesNotReplaceLiveWriteAuthority(t *testing.T) {
	gate, _, runtime := newPathGateFixture(t)
	s := &Installation{Gate: gate, WriteRoots: runtime, authorityMu: &sync.Mutex{}}
	root := pathgrant.Canonical(t.TempDir())
	option := func(id string) hitl.ApprovalOption {
		grant := hitl.ApprovalGrant{
			ID: id, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  root,
				Path:     &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true},
			},
		}
		return hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
			Kind: hitl.AuthorityGenericGrant, Grant: &grant,
		}}}
	}

	_, err := s.InstallApprovalOption(t.Context(), "checkpoint-1", option("grant_a"))
	testutil.FailErr(t, "install first approval", err)
	rollback, err := s.InstallApprovalOption(t.Context(), "checkpoint-2", option("grant_b"))
	testutil.FailErr(t, "install duplicate approval", err)
	rollback()

	grants := gate.ListGrants("chat-1")
	if len(grants) != 1 || grants[0].ID != "grant_a" || grants[0].OwnerOperationID != "checkpoint-1" {
		t.Fatalf("live authority changed installer: %+v", grants)
	}
}

func TestTaskApprovalRenewsExpiredListenAuthority(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	runtime := approvalstate.NewSandboxPortGrantRuntime()
	runtime.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionListen)
	past := time.Now().UTC().Add(-time.Minute)
	_, err = gate.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_a", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:            hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000",
		ExpiresAt:        &past,
		OwnerOperationID: "checkpoint-old",
	})
	testutil.FailErr(t, "seed expired listen grant", err)
	s := &Installation{Gate: gate, Listen: runtime, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{
		ID: "grant_a", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate:  hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:      hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000",
		TTLSeconds: 60,
	}
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityGenericGrant, Grant: &grant,
	}}}

	_, err = s.InstallApprovalOption(t.Context(), "checkpoint-new", option)
	testutil.FailErr(t, "renew listen approval", err)
	grants := gate.ListGrants("chat-1")
	if len(grants) != 1 || grants[0].OwnerOperationID != "checkpoint-new" ||
		grants[0].ExpiresAt == nil || !grants[0].ExpiresAt.After(time.Now().UTC()) {
		t.Fatalf("renewed authority = %+v", grants)
	}
	if ok, ports := runtime.SessionPorts("chat-1"); !ok || len(ports) != 1 || ports[0] != 8000 {
		t.Fatalf("listen view after renew = (%v, %v)", ok, ports)
	}
}

func TestInstallGrantedPathWidensAccess(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, GrantedPaths: rt, authorityMu: &sync.Mutex{}}

	rollback, err := s.InstallApprovalOption(context.Background(), "cp-1", grantedPathOption(t, "/etc/hosts", true))
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, ok := rt.Covers("chat-1", "", "/etc/hosts", grantedpath.ModeWrite); !ok {
		t.Fatal("approving must grant the path it named")
	}
	rollback()
	if _, ok := rt.Covers("chat-1", "", "/etc/hosts", grantedpath.ModeWrite); ok {
		t.Fatal("rollback must remove the granted path")
	}
}

func TestInstallGrantedPathKeepsDirection(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, GrantedPaths: rt, authorityMu: &sync.Mutex{}}

	if _, err := s.InstallApprovalOption(context.Background(), "cp-1", grantedPathOption(t, "/mnt/report.pdf", false)); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, ok := rt.Covers("chat-1", "", "/mnt/report.pdf", grantedpath.ModeRead); !ok {
		t.Fatal("a read answer must grant the read")
	}
	if _, ok := rt.Covers("chat-1", "", "/mnt/report.pdf", grantedpath.ModeWrite); ok {
		t.Fatal("a read answer must not grant the write")
	}
}

func TestGrantedPathRollbackPreservesIndependentApproval(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, GrantedPaths: rt, authorityMu: &sync.Mutex{}}
	first := grantedPathOption(t, "/etc/hosts", true)
	second := grantedPathOption(t, "/etc/hosts", true)
	second.Authority[0].Grant.ID = "grant_fs_second"

	_, err := s.InstallApprovalOption(t.Context(), "cp-1", first)
	testutil.FailErr(t, "install first path approval", err)
	rollback, err := s.InstallApprovalOption(t.Context(), "cp-2", second)
	testutil.FailErr(t, "install second path approval", err)
	if grants := gate.ListGrants("chat-1"); len(grants) != 2 {
		t.Fatalf("installed path grants = %d, want 2", len(grants))
	}
	rollback()
	if _, ok := rt.Covers("chat-1", "", "/etc/hosts", grantedpath.ModeWrite); !ok {
		t.Fatal("rollback removed independent path authority")
	}
}

func TestInstallRetiredGrantedPathDeltaFails(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, GrantedPaths: rt, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{ID: "grant_old", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1"}
	legacy := hitl.ApprovalOption{
		ID: grant.ID, Kind: hitl.ApprovalOptionLease, Scope: grant.Scope,
		DecisionAction: hitl.ApprovalOptionApprove,
		Authority: []hitl.ApprovalAuthorityDelta{{
			Kind: hitl.AuthorityGrantedPath, Grant: &grant, ChatSessionID: "chat-1",
			GrantedPath: &pathgrant.Path{Path: "/etc/hosts", Access: pathgrant.AccessWrite},
		}},
	}
	if _, err := s.InstallApprovalOption(context.Background(), "cp-1", legacy); err == nil {
		t.Fatal("installing retired granted_path delta must fail")
	}
}

func TestInstallGrantedPathTreeCoversDescendants(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, GrantedPaths: rt, authorityMu: &sync.Mutex{}}

	folder := "/srv/sdk"
	_, err := s.InstallApprovalOption(context.Background(), "cp-1", grantedPathOptionAccess(t, pathgrant.Path{
		Path: folder, Access: pathgrant.AccessRead, Tree: true,
	}))
	testutil.FailErr(t, "install tree", err)
	for _, path := range []string{folder, folder + "/release.go", folder + "/pkg/client.go"} {
		if _, ok := rt.Covers("chat-1", "", path, grantedpath.ModeRead); !ok {
			t.Fatalf("%s should be under the installed tree", path)
		}
	}
	if _, ok := rt.Covers("chat-1", "", "/srv/other/release.go", grantedpath.ModeRead); ok {
		t.Fatal("a sibling folder must not be covered")
	}
	if _, ok := rt.Covers("chat-1", "", folder+"/release.go", grantedpath.ModeWrite); ok {
		t.Fatal("a read tree must not grant writes")
	}
}

func TestControlPlanePermitInstallationKeepsReadAndWriteSeparate(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	target := filepath.Join(state, "authority")
	testutil.FailErr(t, "seed state", os.WriteFile(target, []byte("fixture"), 0o600))
	handler := &Installation{
		ReadPaths: approvalstate.NewSandboxPathGrantRuntime(), WriteRoots: approvalstate.NewSandboxPathGrantRuntime(),
	}
	identity := confine.ControlPlaneInvocation{ProjectID: "project", SessionID: "chat", ToolCallID: "call"}
	read, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "capture read binding", err)
	write, err := confine.CaptureControlPlaneAccess(target, confine.AccessWrite, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "capture write binding", err)
	delta := hitl.ApprovalAuthorityDelta{
		Kind:      hitl.AuthorityControlPlanePermit,
		SessionID: identity.SessionID, ToolCallID: identity.ToolCallID, ActionDigest: "read-digest",
		ControlPlaneAccess: &hitl.ApprovalControlPlaneAccess{ProjectID: identity.ProjectID, Binding: read},
	}
	rollback, err := handler.installApprovalDelta(t.Context(), "checkpoint", delta)
	testutil.FailErr(t, "install control-plane read", err)
	if rollback == nil || handler.ReadPaths.ControlPlaneAccess(identity, read, delta.ActionDigest) == nil {
		t.Fatal("the chosen option did not install its read")
	}
	if handler.WriteRoots.ControlPlaneAccess(identity, write, delta.ActionDigest) != nil ||
		handler.ReadPaths.ControlPlaneAccess(identity, write, delta.ActionDigest) != nil {
		t.Fatal("the read option installed write permission")
	}
	rollback()
	if handler.ReadPaths.ControlPlaneAccess(identity, read, delta.ActionDigest) != nil {
		t.Fatal("rollback left the permit live")
	}
}
