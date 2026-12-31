package capabilityadmin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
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
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: access.Path, Path: &access},
		ExpiresAt: &expires,
	}
	return hitl.ApprovalOption{
		ID: grant.ID, Kind: hitl.ApprovalOptionLease, Scope: grant.Scope,
		DecisionAction: hitl.ApprovalOptionApprove,
		Authority:      []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}},
	}
}

func TestApprovalRecoveryRevokesOnlyItsOwnedGrant(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{
		ID: "grant_device", Scope: hitl.ApprovalGrantScopeDevice,
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "example.test"},
		Title:     "Allow host", Coverage: "example.test", GrantedAt: time.Now().UTC(),
		ExpiresWhen: "when revoked", ReaskWhen: "host changes",
		GrantedByPersonID: "person-1",
	}
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}}}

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
	gate, _, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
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
			Kind: hitl.AuthorityGrant, Grant: &grant,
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
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:     hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000",
		ExpiresAt:        &past,
		OwnerOperationID: "checkpoint-old",
	})
	testutil.FailErr(t, "seed expired listen grant", err)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{
		ID: "grant_a", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:     hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000",
		TTLSeconds: 60,
	}
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityGrant, Grant: &grant,
	}}}

	_, err = s.InstallApprovalOption(t.Context(), "checkpoint-new", option)
	testutil.FailErr(t, "renew listen approval", err)
	grants := gate.ListGrants("chat-1")
	if len(grants) != 1 || grants[0].OwnerOperationID != "checkpoint-new" ||
		grants[0].ExpiresAt == nil || !grants[0].ExpiresAt.After(time.Now().UTC()) {
		t.Fatalf("renewed authority = %+v", grants)
	}
	if ok, ports := runtime.SessionPortsForProject("chat-1", ""); !ok || len(ports) != 1 || ports[0] != 8000 {
		t.Fatalf("listen view after renew = (%v, %v)", ok, ports)
	}
}

func TestInstallGrantedPathWidensAccess(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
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
	gate, rt, _ := newPathGateFixture(t)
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
	gate, rt, _ := newPathGateFixture(t)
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

func TestInstallRetiredAuthorityDeltaFails(t *testing.T) {
	gate, _, _ := newPathGateFixture(t)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	grant := hitl.ApprovalGrant{ID: "grant_old", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1"}
	legacy := hitl.ApprovalOption{
		ID: grant.ID, Kind: hitl.ApprovalOptionLease, Scope: grant.Scope,
		DecisionAction: hitl.ApprovalOptionApprove,
		Authority: []hitl.ApprovalAuthorityDelta{{
			Kind: hitl.AuthorityDeltaKind("retired_authority_kind"), Grant: &grant, ChatSessionID: "chat-1",
		}},
	}
	if _, err := s.InstallApprovalOption(context.Background(), "cp-1", legacy); err == nil {
		t.Fatal("installing retired authority delta must fail")
	}
}

func TestInstallGrantedPathTreeCoversDescendants(t *testing.T) {
	gate, rt, _ := newPathGateFixture(t)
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

func TestAllFourAuthorityKindsInstallAndRollback(t *testing.T) {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}

	// 1. current_action
	curOpt := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityCurrentAction}}}
	rbCur, err := s.InstallApprovalOption(t.Context(), "cp-cur", curOpt)
	testutil.FailErr(t, "install current_action", err)
	rbCur()
	testutil.FailErr(t, "rollback current_action", s.RollbackApprovalOption(t.Context(), "cp-cur", curOpt))

	// 2. grant
	grant := hitl.ApprovalGrant{
		ID: "g-four-kinds", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "example.com", Host: &hitl.HostSubject{Pattern: "example.com"}},
	}
	grantOpt := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}}}
	_, err = s.InstallApprovalOption(t.Context(), "cp-grant", grantOpt)
	testutil.FailErr(t, "install grant", err)
	if len(gate.ListGrants("chat-1")) != 1 {
		t.Fatalf("installed grants = %d, want 1", len(gate.ListGrants("chat-1")))
	}
	testutil.FailErr(t, "rollback grant", s.RollbackApprovalOption(t.Context(), "cp-grant", grantOpt))
	if len(gate.ListGrants("chat-1")) != 0 {
		t.Fatalf("grants after rollback = %d, want 0", len(gate.ListGrants("chat-1")))
	}

	// 3. ask_quiet
	quietID := hitl.QuietRecordID("chat-1", "reason:k", 0)
	quietOpt := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityAskQuiet, ChatSessionID: "chat-1",
		AskQuiet: &hitl.AskQuietDelta{ID: quietID, Key: "reason:k", Label: "Quiet"},
	}}}
	_, err = s.InstallApprovalOption(t.Context(), "cp-quiet", quietOpt)
	testutil.FailErr(t, "install ask_quiet", err)
	if len(gate.ListAskQuiets("chat-1")) != 1 {
		t.Fatalf("installed quiets = %d, want 1", len(gate.ListAskQuiets("chat-1")))
	}
	testutil.FailErr(t, "rollback ask_quiet", s.RollbackApprovalOption(t.Context(), "cp-quiet", quietOpt))
	if len(gate.ListAskQuiets("chat-1")) != 0 {
		t.Fatalf("quiets after rollback = %d, want 0", len(gate.ListAskQuiets("chat-1")))
	}

	// 4. trust_destination (rollback with nil LLMService is a safe no-op; install requires LLMService)
	trustOpt := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityTrustDestination,
		TrustDestination: &hitl.TrustDestinationDelta{
			ProviderID: "prov-1", DestinationID: "dest-1", Label: "Provider",
		},
	}}}
	if _, err := s.InstallApprovalOption(t.Context(), "cp-trust", trustOpt); err == nil {
		t.Fatal("expected trust_destination without LLMService to fail")
	}
	testutil.FailErr(t, "rollback trust_destination", s.RollbackApprovalOption(t.Context(), "cp-trust", trustOpt))

	// With a configured LLMService, trust_destination installs, preserves unchanged
	// repeat installs, ignores mismatched checkpoint rollbacks, and withdraws on
	// both matched RollbackApprovalOption and the returned undo closure.
	llmDir := t.TempDir()
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(llmDir, "providers.local.yaml"))
	testutil.FailErr(t, "load provider catalog", err)
	creds := credentialstest.Open(t, filepath.Join(llmDir, "vault.age"))
	registry, err := llm.NewRegistry(t.Context(), catalog, creds, nil)
	testutil.FailErr(t, "create provider registry", err)
	llmSvc := &llm.Service{Catalog: catalog, Registry: registry, Credentials: creds}
	t.Cleanup(func() {
		testutil.FailErr(t, "close llm service", llmSvc.Close(context.WithoutCancel(t.Context())))
	})
	var providerID, destID string
	for _, entry := range catalog.List() {
		if d := entry.SecretDestinationID(); d != "" && !entry.SecretScreenTrusted() {
			providerID, destID = entry.ID, d
			break
		}
	}
	if providerID == "" {
		t.Fatal("catalog has no untrusted provider destination for trust_destination test")
	}
	s.LLMService = llmSvc
	configuredTrust := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{{
		Kind: hitl.AuthorityTrustDestination,
		TrustDestination: &hitl.TrustDestinationDelta{
			ProviderID: providerID, DestinationID: destID, Label: "Provider",
		},
	}}}
	_, err = s.InstallApprovalOption(t.Context(), "cp-trust-1", configuredTrust)
	testutil.FailErr(t, "install configured trust_destination", err)
	if entry, ok := catalog.Get(providerID); !ok || !entry.SecretScreenTrusted() || entry.SecretScreenTrustOperation != "cp-trust-1" {
		t.Fatalf("after install: ok=%v entry=%+v", ok, entry)
	}
	// Repeat install under another checkpoint is unchanged and must not steal ownership.
	undoRepeat, err := s.InstallApprovalOption(t.Context(), "cp-trust-other", configuredTrust)
	testutil.FailErr(t, "repeat install trust_destination", err)
	undoRepeat()
	if entry, ok := catalog.Get(providerID); !ok || !entry.SecretScreenTrusted() || entry.SecretScreenTrustOperation != "cp-trust-1" {
		t.Fatalf("repeat undo withdrew original trust: ok=%v entry=%+v", ok, entry)
	}
	// Mismatched checkpoint rollback leaves trust intact; matched rollback withdraws it.
	testutil.FailErr(t, "foreign rollback trust_destination", s.RollbackApprovalOption(t.Context(), "cp-trust-other", configuredTrust))
	if entry, ok := catalog.Get(providerID); !ok || !entry.SecretScreenTrusted() {
		t.Fatalf("foreign rollback withdrew trust: ok=%v entry=%+v", ok, entry)
	}
	testutil.FailErr(t, "matched rollback trust_destination", s.RollbackApprovalOption(t.Context(), "cp-trust-1", configuredTrust))
	if entry, ok := catalog.Get(providerID); !ok || entry.SecretScreenTrusted() {
		t.Fatalf("matched rollback left trust active: ok=%v entry=%+v", ok, entry)
	}
	// Re-install and verify the returned undo withdraws it.
	undoTrust, err := s.InstallApprovalOption(t.Context(), "cp-trust-2", configuredTrust)
	testutil.FailErr(t, "re-install configured trust_destination", err)
	if entry, ok := catalog.Get(providerID); !ok || !entry.SecretScreenTrusted() {
		t.Fatalf("re-install did not set trust: ok=%v entry=%+v", ok, entry)
	}
	undoTrust()
	if entry, ok := catalog.Get(providerID); !ok || entry.SecretScreenTrusted() {
		t.Fatalf("returned undo left trust active: ok=%v entry=%+v", ok, entry)
	}
}

func TestMigratedOldShapeApprovalsReplaySameAuthority(t *testing.T) {
	writeRoot := pathgrant.Canonical(t.TempDir())
	readDir := pathgrant.Canonical(t.TempDir())
	readFile := filepath.Join(readDir, "secret.pem")
	grantedDir := pathgrant.Canonical(t.TempDir())
	database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "replay.db"))
	testutil.FailErr(t, "open replay db", err)
	t.Cleanup(func() { _ = database.Close() })

	_, err = database.Exec(`
CREATE TABLE sessions (id TEXT PRIMARY KEY) STRICT;
INSERT INTO sessions VALUES ('chat-1');
CREATE TABLE chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL, checkpoint_id TEXT NOT NULL, delta_json TEXT NOT NULL,
    created_at TEXT NOT NULL, expires_at TEXT,
    authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (chat_session_id, id)
) STRICT, WITHOUT ROWID;
CREATE TABLE checkpoints (
    id TEXT PRIMARY KEY, kind TEXT NOT NULL, payload_json TEXT,
    authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE TABLE approval_operations (
    checkpoint_id TEXT PRIMARY KEY, session_id TEXT NOT NULL, option_id TEXT NOT NULL,
    option_json TEXT NOT NULL, status TEXT NOT NULL, committed_at TEXT,
    authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT ''
) STRICT;
`)
	testutil.FailErr(t, "create replay schema", err)

	oldOps := oldShapeApprovals(writeRoot, readFile, grantedDir)
	for _, op := range oldOps {
		_, err := database.Exec(`INSERT INTO approval_operations (checkpoint_id, session_id, option_id, option_json, status) VALUES (?, 'chat-1', ?, ?, 'committed')`,
			op.cpID, op.cpID, op.optJSON)
		testutil.FailErr(t, "seed "+op.cpID, err)
	}

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration", err)
	testutil.FailErr(t, "apply authority-kinds", migrations.AuthorityKinds().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit migration", tx.Commit())

	for _, op := range oldOps {
		t.Run(op.cpID, func(t *testing.T) {
			var rewritten string
			testutil.FailErr(t, "read "+op.cpID, database.QueryRow(`SELECT option_json FROM approval_operations WHERE checkpoint_id = ?`, op.cpID).Scan(&rewritten))
			var opt hitl.ApprovalOption
			testutil.FailErr(t, "decode "+op.cpID, json.Unmarshal([]byte(rewritten), &opt))
			if len(opt.Authority) != 1 || opt.Authority[0].Kind != hitl.AuthorityGrant {
				t.Fatalf("%s: rewritten authority = %+v, want single grant", op.cpID, opt.Authority)
			}
			env := newReplayEnv()
			op.assertBefore(t, env)
			_, err := env.installer.InstallApprovalOption(t.Context(), op.cpID, opt)
			testutil.FailErr(t, "replay "+op.cpID, err)
			op.assertAfter(t, env)
		})
	}
}

// replayEnv holds the authority of one engine run.
type replayEnv struct {
	gate      *settings.RuleApprovalGate
	pathRT    *grantedpath.Runtime
	listenRT  *approvalstate.SandboxPortGrantRuntime
	connRT    *approvalstate.SandboxPortGrantRuntime
	dipRT     *approvalstate.DirectIPCapabilityRuntime
	installer *Installation
}

func newReplayEnv() replayEnv {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	pathRT := grantedpath.NewRuntime()
	pathRT.SetPathGrantsSource(gate.PathGrants)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionListen)
	connRT := approvalstate.NewSandboxPortGrantRuntime()
	connRT.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionConnect)
	dipRT := approvalstate.NewDirectIPCapabilityRuntime(gate)
	return replayEnv{
		gate:      gate,
		pathRT:    pathRT,
		listenRT:  listenRT,
		connRT:    connRT,
		dipRT:     dipRT,
		installer: &Installation{Gate: gate, authorityMu: &sync.Mutex{}},
	}
}

type oldShapeApproval struct {
	cpID, optJSON string
	assertBefore  func(t *testing.T, e replayEnv)
	assertAfter   func(t *testing.T, e replayEnv)
}

// oldShapeApprovals lists one approval of each retired kind and the authority it must give again.
func oldShapeApprovals(writeRoot, readFile, grantedDir string) []oldShapeApproval {
	return []oldShapeApproval{
		{
			cpID:    "op-wr",
			optJSON: fmt.Sprintf(`{"id":"wr","authority":[{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":"g-wr","scope":"chat","predicate":{"category":"write_root","pattern":%q}}}]}`, writeRoot, writeRoot),
			assertBefore: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", filepath.Join(writeRoot, "a.txt"), grantedpath.ModeWrite); ok {
					t.Fatal("write_root covered before replay")
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", filepath.Join(writeRoot, "a.txt"), grantedpath.ModeWrite); !ok {
					t.Fatal("replayed write_root_chat did not grant write coverage")
				}
				if _, ok := e.pathRT.Covers("chat-1", "", readFile, grantedpath.ModeRead); ok {
					t.Fatal("replayed write_root_chat leaked coverage to separate readFile")
				}
			},
		},
		{
			cpID:    "op-rp",
			optJSON: fmt.Sprintf(`{"id":"rp","authority":[{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"g-rp","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}]}`, readFile, readFile),
			assertBefore: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", readFile, grantedpath.ModeRead); ok {
					t.Fatal("read_path covered before replay")
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", readFile, grantedpath.ModeRead); !ok {
					t.Fatal("replayed read_path_chat did not grant read coverage")
				}
				if _, ok := e.pathRT.Covers("chat-1", "", readFile, grantedpath.ModeWrite); ok {
					t.Fatal("replayed read_path_chat unexpectedly granted write coverage")
				}
			},
		},
		{
			cpID:    "op-gp",
			optJSON: fmt.Sprintf(`{"id":"gp","authority":[{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":"g-gp","scope":"chat","predicate":{"category":"path","pattern":%q}}}]}`, grantedDir, grantedDir),
			assertBefore: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", filepath.Join(grantedDir, "doc.txt"), grantedpath.ModeRead); ok {
					t.Fatal("granted_path covered before replay")
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if _, ok := e.pathRT.Covers("chat-1", "", filepath.Join(grantedDir, "doc.txt"), grantedpath.ModeRead); !ok {
					t.Fatal("replayed granted_path did not grant read tree coverage")
				}
				if _, ok := e.pathRT.Covers("chat-1", "", filepath.Join(grantedDir, "doc.txt"), grantedpath.ModeWrite); ok {
					t.Fatal("replayed read-only granted_path unexpectedly granted write coverage")
				}
			},
		},
		{
			cpID:    "op-listen",
			optJSON: `{"id":"listen","authority":[{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[8080],"grant":{"id":"g-listen","scope":"chat","predicate":{"category":"local_listen","pattern":"8080"}}}]}`,
			assertBefore: func(t *testing.T, e replayEnv) {
				if ok, ports := e.listenRT.SessionPortsForProject("chat-1", ""); ok || len(ports) != 0 {
					t.Fatalf("listen ports before replay = (%v, %v), want none", ok, ports)
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if ok, ports := e.listenRT.SessionPortsForProject("chat-1", ""); !ok || len(ports) != 1 || ports[0] != 8080 {
					t.Fatalf("replayed local_listen_chat ports = (%v, %v), want [8080]", ok, ports)
				}
				if ok, ports := e.connRT.SessionPortsForProject("chat-1", ""); ok || len(ports) != 0 {
					t.Fatalf("replayed local_listen_chat leaked connect ports = (%v, %v)", ok, ports)
				}
			},
		},
		{
			cpID:    "op-conn",
			optJSON: `{"id":"conn","authority":[{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[9090],"grant":{"id":"g-conn","scope":"chat","predicate":{"category":"loopback_connect","pattern":"9090"}}}]}`,
			assertBefore: func(t *testing.T, e replayEnv) {
				if ok, ports := e.connRT.SessionPortsForProject("chat-1", ""); ok || len(ports) != 0 {
					t.Fatalf("connect ports before replay = (%v, %v), want none", ok, ports)
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if ok, ports := e.connRT.SessionPortsForProject("chat-1", ""); !ok || len(ports) != 1 || ports[0] != 9090 {
					t.Fatalf("replayed loopback_connect_chat ports = (%v, %v), want [9090]", ok, ports)
				}
				if ok, ports := e.listenRT.SessionPortsForProject("chat-1", ""); ok || len(ports) != 0 {
					t.Fatalf("replayed loopback_connect_chat leaked listen ports = (%v, %v)", ok, ports)
				}
			},
		},
		{
			cpID:    "op-dip",
			optJSON: `{"id":"dip","authority":[{"kind":"direct_ip_chat","chat_session_id":"chat-1","grant":{"id":"g-dip","scope":"chat","predicate":{"category":"direct_ip","pattern":"roots:direct"}},"direct_ip_lease":{"ActionDigest":"a1","RequestDigest":"r1","ConfinementDigest":"c1","ChatConfinementDigest":"roots:direct"}}]}`,
			assertBefore: func(t *testing.T, e replayEnv) {
				if e.dipRT.LeaseCovers("chat-1", hitl.DirectIPLease{ActionDigest: "a1", RequestDigest: "r1", ConfinementDigest: "c1", ChatConfinementDigest: "roots:direct"}) {
					t.Fatal("direct_ip_chat covered before replay")
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if !e.dipRT.LeaseCovers("chat-1", hitl.DirectIPLease{ActionDigest: "a1", RequestDigest: "r1", ConfinementDigest: "c1", ChatConfinementDigest: "roots:direct"}) {
					t.Fatal("replayed direct_ip_chat did not cover its lease")
				}
			},
		},
		{
			cpID:    "op-dip-once",
			optJSON: `{"id":"dip-once","authority":[{"kind":"direct_ip_permit","session_id":"chat-1","tool_call_id":"call-1","action_digest":"a2","direct_ip_lease":{"ActionDigest":"a2","RequestDigest":"r2","ConfinementDigest":"c2"}}]}`,
			assertBefore: func(t *testing.T, e replayEnv) {
				if e.dipRT.Authorized(hitl.EffectPermitIdentity{SessionID: "chat-1", ToolCallID: "call-1"}, "a2") {
					t.Fatal("direct_ip_permit authorized before replay")
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				if !e.dipRT.Authorized(hitl.EffectPermitIdentity{SessionID: "chat-1", ToolCallID: "call-1"}, "a2") {
					t.Fatal("replayed direct_ip_permit did not authorize its once permit")
				}
			},
		},
		{
			cpID:    "op-gen",
			optJSON: `{"id":"gen","authority":[{"kind":"generic_grant","grant":{"id":"g-gen","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"host","pattern":"api.example.com"}}}]}`,
			assertBefore: func(t *testing.T, e replayEnv) {
				if grants := e.gate.ListGrants("chat-1"); len(grants) != 0 {
					t.Fatalf("chat grants before replay = %+v, want empty", grants)
				}
			},
			assertAfter: func(t *testing.T, e replayEnv) {
				grants := e.gate.ListGrants("chat-1")
				if len(grants) != 1 || grants[0].ID != "g-gen" {
					t.Fatalf("replayed generic_grant list = %+v, want [g-gen]", grants)
				}
				if grants[0].Predicate.Category != hitl.ApprovalGrantCategoryHost || grants[0].Predicate.Pattern != "api.example.com" {
					t.Fatalf("replayed generic_grant = %+v, want host/api.example.com", grants[0])
				}
			},
		},
	}
}
