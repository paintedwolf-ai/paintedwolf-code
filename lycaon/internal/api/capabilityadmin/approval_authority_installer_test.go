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

func grantedPathOptionAccess(t *testing.T, access pathgrant.Path) hitl.ApprovalOption {
	t.Helper()
	expires := time.Now().UTC().Add(time.Hour)
	grant := hitl.ApprovalGrant{
		ID: "grant_fs", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: access.Path, Path: &access},
		ExpiresAt: &expires,
	}
	return hitl.ApprovalOption{
		ID: grant.ID, Kind: hitl.ApprovalOptionLease, Scope: grant.Scope,
		DecisionAction: hitl.ApprovalOptionApprove,
		Authority:      []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGenericGrant, Grant: &grant}},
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

func TestTaskApprovalRenewsExpiredListenAuthority(t *testing.T) {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionListen)
	past := time.Now().UTC().Add(-time.Minute)
	_, err := gate.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_a", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)",
			LocalPort: &hitl.LocalPort{Port: 8000, Listen: true},
		},
		ExpiresAt: &past, OwnerOperationID: "checkpoint-old",
	})
	testutil.FailErr(t, "seed expired port grant", err)

	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{
		ID: "grant_a", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)",
			LocalPort: &hitl.LocalPort{Port: 8000, Listen: true},
		},
		TTLSeconds: 60,
	}
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityGenericGrant, Grant: &grant, TTLSeconds: 60,
	}}}

	_, err = s.InstallApprovalOption(t.Context(), "checkpoint-new", option)
	testutil.FailErr(t, "renew listen approval", err)
	ok, ports := listenRT.SessionPorts("chat-1")
	if !ok || len(ports) != 1 || ports[0] != 8000 {
		t.Fatalf("renewed ports = (%v, %v), want (true, [8000])", ok, ports)
	}
}

func TestInstallGrantedPathWidensAccess(t *testing.T) {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(gate.PathGrants)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}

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
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(gate.PathGrants)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}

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
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(gate.PathGrants)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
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

func TestInstallGrantedPathTreeCoversDescendants(t *testing.T) {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	rt := grantedpath.NewRuntime()
	rt.SetPathGrantsSource(gate.PathGrants)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}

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
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetGrantStore(gate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetGrantStore(gate)
	handler := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	identity := confine.ControlPlaneInvocation{ProjectID: "project", SessionID: "chat", ToolCallID: "call"}
	read, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "capture read binding", err)
	write, err := confine.CaptureControlPlaneAccess(target, confine.AccessWrite, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "capture write binding", err)
	delta := hitl.ControlPlaneOnceGrantDelta(identity, "read-digest", read)
	rollback, err := handler.installApprovalDelta(t.Context(), "checkpoint", delta)
	testutil.FailErr(t, "install control-plane read", err)
	if rollback == nil || readRT.ControlPlaneAccess(identity, read, "read-digest") == nil {
		t.Fatal("the chosen option did not install its read")
	}
	if writeRT.ControlPlaneAccess(identity, write, "read-digest") != nil ||
		readRT.ControlPlaneAccess(identity, write, "read-digest") != nil {
		t.Fatal("the read option installed write permission")
	}
	// Control-plane once permits must never appear in Saved approvals.
	if len(gate.ListGrants("chat")) != 0 {
		t.Fatal("once control-plane permit appeared in saved approvals list")
	}
	rollback()
	if readRT.ControlPlaneAccess(identity, read, "read-digest") != nil {
		t.Fatal("rollback left the permit live")
	}
}
