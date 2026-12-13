package capabilityadmin

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func listGrantsHTTP(t *testing.T, h *Handler, query string) wire.ApprovalGrantsResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/approval-grants"+query, nil)
	rec := httptest.NewRecorder()
	h.Inventory.HandleListApprovalGrants(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/approval-grants%s status %d: %s", query, rec.Code, rec.Body.String())
	}
	var out wire.ApprovalGrantsResponse
	testutil.FailErr(t, "decode approval grants", json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func revokeGrantHTTP(t *testing.T, h *Handler, id string) wire.ApprovalGrantRevokeResult {
	t.Helper()
	body, err := json.Marshal(wire.RevokeApprovalGrantsRequest{IDs: []string{id}})
	testutil.FailErr(t, "encode revoke request", err)
	req := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Grants.HandleRevokeApprovalGrants(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/approval-grants/revoke status %d: %s", rec.Code, rec.Body.String())
	}
	var out wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode revoke response", json.Unmarshal(rec.Body.Bytes(), &out))
	if len(out.Results) != 1 {
		t.Fatalf("revoke results = %+v, want 1", out.Results)
	}
	return out.Results[0]
}

// TestSavedApprovalsI8AcrossKindsAndScopes proves I8 across every grant kind
// and scope (chat, project, device, plus attached external path grants), and
// verifies that once grants are never listed.
//
//nolint:funlen // One table walk over every saved approval kind and scope.
func TestSavedApprovalsI8AcrossKindsAndScopes(t *testing.T) {
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(gate.Close)
	wireHostEgressEnforcement(t, gate)
	ledger := &fakeChatGrantLedger{ids: map[string]bool{}}
	handler := New(&httpio.Responder{}, withHost(t, Deps{
		Settings:  &settings.Service{Approvals: store},
		Gate:      gate,
		Authority: Authority{ChatGrants: ledger},
	}))
	h := &handler

	grantedRT := grantedpath.NewRuntime()
	grantedRT.SetPathGrantsSource(gate.PathGrants)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(gate.PathGrants, pathgrant.AccessWrite)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionListen)
	socketsRT := approvalstate.NewSocketCapabilityRuntime(gate)
	directIPRT := approvalstate.NewDirectIPCapabilityRuntime(gate)

	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	projectID := "11111111-1111-1111-1111-111111111111"
	chatID := "22222222-2222-2222-2222-222222222222"

	dir := pathgrant.Canonical(t.TempDir())
	chatFile := filepath.Join(dir, "exact.txt")
	attachedDir := filepath.Join(dir, "attached")
	projectDir := filepath.Join(dir, "proj-tree")
	deviceDir := filepath.Join(dir, "dev-tree")
	for _, p := range []string{attachedDir, projectDir, deviceDir} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(p, 0o755))
	}
	testutil.FailErr(t, "write file", os.WriteFile(chatFile, []byte("ok"), 0o644))

	sockRoot, err := os.MkdirTemp("/tmp", "i8s-") //nolint:usetesting // Kernel Unix socket path length limit.
	testutil.FailErr(t, "socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockRoot) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(sockRoot, "state"))
	sockPath := filepath.Join(sockRoot, "svc.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = ln.Close() })
	sockTarget, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "resolve socket", err)
	sockOwner, err := socketref.Capture(sockPath)
	testutil.FailErr(t, "capture socket", err)
	t.Cleanup(sockOwner.Close)
	sockTarget.Binding = sockOwner.Binding()

	lease := hitl.DirectIPLease{
		ActionDigest: "act-i8", RequestDigest: "req-i8", ConfinementDigest: "conf-i8",
		ChatConfinementDigest: "roots:i8", CommandSummary: "curl https://www.gutenberg.org/cache/epub/1342/pg1342.txt",
		DeclaredDestinations: []string{"203.0.113.10:443"},
	}
	egressCmd := confine.EgressCommand{
		ProjectID:     projectID,
		ProjectDir:    dir,
		SessionID:     chatID,
		RootSessionID: chatID,
		ToolCallID:    "egress-saved-i8",
	}
	hostWitness := hitl.BoundaryWitness(hitl.Contained{
		FSJailed: true,
		Egress:   hitl.ContainedEgressProxy,
		Roots:    []string{dir},
	})
	hostSubj := hitl.HostSubjectFromPattern("*.example.test")

	grantsToInstall := []hitl.ApprovalGrant{
		{
			ID: "grant_path_chat_file", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID, ProjectID: projectID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `" + chatFile + "`", GrantedAt: now,
			ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: chatFile, Path: &pathgrant.Path{Path: chatFile, Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_path_attached_folder", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID, Source: "attachment",
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + attachedDir + "`", GrantedAt: now,
			ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: attachedDir, Path: &pathgrant.Path{Path: attachedDir, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_path_project", Scope: hitl.ApprovalGrantScopeProject, ProjectID: projectID, ProjectDir: dir,
			Title: hitl.TitleAllowForThisProject, Coverage: "reads within `" + projectDir + "`", GrantedAt: now, ExpiresAt: &future,
			ExpiresWhen: hitl.ExpiresIn7DaysOrRevoked, ReaskWhen: "project changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: projectDir, Path: &pathgrant.Path{Path: projectDir, Access: pathgrant.AccessRead, Tree: true}},
		},
		{
			ID: "grant_path_device", Scope: hitl.ApprovalGrantScopeDevice,
			Title: hitl.TitleAllowOnThisDevice, Coverage: "writes within `" + deviceDir + "`", GrantedAt: now, ExpiresAt: &future,
			ExpiresWhen: hitl.ExpiresIn30DaysOrRevoked, ReaskWhen: "root changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: deviceDir, Path: &pathgrant.Path{Path: deviceDir, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_port_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "listen on localhost:18765", GrantedAt: now,
			ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "18765 (listen)", LocalPort: &hitl.LocalPort{Port: 18765, Listen: true}},
		},
		{
			ID: "grant_sock_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "connect to `" + sockTarget.ApprovedPath + "`", GrantedAt: now,
			ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "socket changes",
			ApprovedPath: sockTarget.ApprovedPath, ResolvedPath: sockTarget.ResolvedPath, Binding: sockTarget.Binding,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategorySocketPath, Pattern: sockTarget.ApprovedPath,
				Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{
					ApprovedPath: sockTarget.ApprovedPath, ResolvedPath: sockTarget.ResolvedPath, Binding: sockTarget.Binding,
				}}},
			},
		},
		{
			ID: "grant_direct_ip_chat", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "direct network for this chat", GrantedAt: now,
			ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: lease.CommandSummary, DirectIP: &hitl.DirectIPSubject{Lease: lease}},
		},
		{
			ID: "grant_host_project", Scope: hitl.ApprovalGrantScopeProject, ProjectID: projectID,
			Title: hitl.TitleAllowForThisProject, Coverage: "requests to *.example.test", GrantedAt: now, ExpiresAt: &future,
			ExpiresWhen: hitl.ExpiresIn7DaysOrRevoked, ReaskWhen: "host changes",
			Witness:   hostWitness,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "*.example.test", Host: &hostSubj},
		},
	}

	for _, g := range grantsToInstall {
		gCopy := g
		if gCopy.Scope == hitl.ApprovalGrantScopeChat {
			ledger.ids[gCopy.ID] = true
		} else if gCopy.GrantedByPersonID == "" {
			gCopy.GrantedByPersonID = testutil.HostOwner().ID
		}
		_, err := h.Installation.InstallApprovalOption(t.Context(), "cp-"+gCopy.ID, hitl.ApprovalOption{
			Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &gCopy}},
		})
		testutil.FailErr(t, "install "+gCopy.ID, err)
	}
	sockOwner.Close()

	// Install a once permit and verify it is NOT listed in Saved approvals.
	onceDelta := hitl.DirectIPOnceGrantDelta(hitl.EffectPermitIdentity{
		SessionID: chatID, ToolCallID: "tc-once", ExecutionID: "exec-once",
	}, lease)
	_, err = h.Installation.InstallApprovalOption(t.Context(), "cp-once", hitl.ApprovalOption{
		Authority: []hitl.ApprovalAuthorityDelta{onceDelta},
	})
	testutil.FailErr(t, "install once permit", err)

	// List all grants: exactly one row per non-once grant.
	listed := listGrantsHTTP(t, h, "")
	if len(listed.Grants) != len(grantsToInstall) {
		t.Fatalf("listed %d grants, want %d: %+v", len(listed.Grants), len(grantsToInstall), listed.Grants)
	}
	byID := map[string]wire.ApprovalGrant{}
	for _, row := range listed.Grants {
		if _, dup := byID[row.ID]; dup {
			t.Fatalf("duplicate grant row %q", row.ID)
		}
		if row.Subject.Kind == "" || row.Subject.Title == "" || len(row.Subject.Targets) == 0 {
			t.Fatalf("grant %q missing subject: %+v", row.ID, row.Subject)
		}
		byID[row.ID] = row
	}
	if byID["grant_path_chat_file"].Subject.Summary != "exact.txt only" {
		t.Fatalf("file grant summary = %q, want exact.txt only", byID["grant_path_chat_file"].Subject.Summary)
	}
	if byID["grant_path_attached_folder"].Subject.Summary != "everything in attached/" {
		t.Fatalf("attached folder grant summary = %q, want everything in attached/", byID["grant_path_attached_folder"].Subject.Summary)
	}

	// Verify real enforcement points see every grant before revocation (reusing UA08 assertions).
	if _, ok := grantedRT.Covers(chatID, projectID, chatFile, grantedpath.ModeWrite); !ok {
		t.Fatal("chat file grant not active before revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(attachedDir, "sub.txt"), grantedpath.ModeWrite); !ok {
		t.Fatal("attached folder grant not active before revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(projectDir, "a.txt"), grantedpath.ModeRead); !ok {
		t.Fatal("project read grant not active before revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(deviceDir, "b.txt"), grantedpath.ModeWrite); !ok {
		t.Fatal("device write grant not active before revoke")
	}
	assertLocalPortEnforcement(t, listenRT, chatID, dir, 18765, true)
	assertSocketEnforcement(t, socketsRT, chatID, dir, sockTarget, true)
	assertDirectIPEnforcement(t, directIPRT, chatID, dir, lease, true)
	assertHostEgressEnforcement(t, egressCmd, "api.example.test", true)

	// Revoke every grant by ID and verify list, ledger, store, and real enforcement points refuse.
	for _, g := range grantsToInstall {
		res := revokeGrantHTTP(t, h, g.ID)
		if !res.Revoked {
			t.Fatalf("revoke %q failed: %+v", g.ID, res)
		}
	}
	if after := listGrantsHTTP(t, h, ""); len(after.Grants) != 0 {
		t.Fatalf("grants left after revoking all: %+v", after.Grants)
	}
	if len(ledger.ids) != 0 {
		t.Fatalf("chat_grants ledger rows left after revoke: %v", ledger.ids)
	}
	if len(store.GlobalGrants()) != 0 {
		t.Fatalf("approvals.yaml grants left after revoke: %+v", store.GlobalGrants())
	}
	if _, ok := grantedRT.Covers(chatID, projectID, chatFile, grantedpath.ModeWrite); ok {
		t.Fatal("chat file grant still active after revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(attachedDir, "sub.txt"), grantedpath.ModeWrite); ok {
		t.Fatal("attached folder grant still active after revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(projectDir, "a.txt"), grantedpath.ModeRead); ok {
		t.Fatal("project read grant still active after revoke")
	}
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(deviceDir, "b.txt"), grantedpath.ModeWrite); ok {
		t.Fatal("device write grant still active after revoke")
	}
	if len(writeRT.SessionWriteRoots(chatID, projectID)) != 0 {
		t.Fatal("write root view still active after revoke")
	}
	assertLocalPortEnforcement(t, listenRT, chatID, dir, 18765, false)
	assertSocketEnforcement(t, socketsRT, chatID, dir, sockTarget, false)
	assertDirectIPEnforcement(t, directIPRT, chatID, dir, lease, false)
	afterEgressCmd := egressCmd
	afterEgressCmd.ToolCallID = "egress-saved-i8-after"
	assertHostEgressEnforcement(t, afterEgressCmd, "api.example.test", false)
}

// TestDevStoreEveningReplaySavedApprovalsList replays the 2026-12-06 dev-store
// evening sequence as fixtures and verifies Saved approvals lists exactly one
// row per approval with unified subjects.
func TestDevStoreEveningReplaySavedApprovalsList(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(gate.Close)
	handler := New(&httpio.Responder{}, withHost(t, Deps{
		Settings: &settings.Service{Approvals: store},
		Gate:     gate,
	}))
	h := &handler

	now := time.Now().UTC().Truncate(time.Second)
	base := now.Add(-8 * time.Hour)
	chatID := "33333333-3333-3333-3333-333333333333"
	projectID := "44444444-4444-4444-4444-444444444444"
	exp7d := base.Add(7 * 24 * time.Hour)

	swiftPM := pathgrant.Canonical(filepath.Join(t.TempDir(), "swiftpm"))
	tempItems := pathgrant.Canonical(filepath.Join(t.TempDir(), "TemporaryItems"))
	ptest2 := pathgrant.Canonical(filepath.Join(t.TempDir(), "ptest2"))
	for _, d := range []string{swiftPM, tempItems, ptest2} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}

	gutenberg := hitl.HostSubjectFromPattern("www.gutenberg.org")
	replay := []hitl.ApprovalGrant{
		{
			ID: "grant_evening_01_port", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "listen and connect on localhost:8765",
			GrantedAt: base, ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8765 (listen, connect)", LocalPort: &hitl.LocalPort{Port: 8765, Listen: true, Connect: true}},
		},
		{
			ID: "grant_evening_02_open", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "run commands outside the sandbox",
			GrantedAt: base.Add(28 * time.Second), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: "host_execution"},
		},
		{
			ID: "grant_evening_03_page", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/tmp_page_new.html`",
			GrantedAt: base.Add(2*time.Hour + 30*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/tmp_page_new.html", Path: &pathgrant.Path{Path: "/tmp_page_new.html", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_04_pytest", Scope: hitl.ApprovalGrantScopeProject, ProjectID: projectID,
			Title: hitl.TitleAllowForThisProject, Coverage: "run pytest@9.2.0",
			GrantedAt: base.Add(2*time.Hour + 40*time.Minute), ExpiresAt: &exp7d, ExpiresWhen: hitl.ExpiresIn7DaysOrRevoked, ReaskWhen: "version changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPackageCoordinate, Pattern: "pytest@9.2.0"},
		},
		{
			ID: "grant_evening_05_direct", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "direct network for curl",
			GrantedAt: base.Add(5*time.Hour + 2*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: "curl -o Books/1342.txt https://www.gutenberg.org/...",
				DirectIP: &hitl.DirectIPSubject{Lease: hitl.DirectIPLease{
					ActionDigest: "act-curl", RequestDigest: "req-curl", ConfinementDigest: "conf-curl",
					ChatConfinementDigest: "roots:curl", CommandSummary: "curl -o Books/1342.txt https://www.gutenberg.org/...",
				}},
			},
		},
		{
			ID: "grant_evening_06_gutenberg", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "requests to www.gutenberg.org",
			GrantedAt: base.Add(5*time.Hour + 2*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "host changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "www.gutenberg.org", Host: &gutenberg},
		},
		{
			ID: "grant_evening_07_swiftpm", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + swiftPM + "`",
			GrantedAt: base.Add(5*time.Hour + 4*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: swiftPM, Path: &pathgrant.Path{Path: swiftPM, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_evening_08_tempitems", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + tempItems + "`",
			GrantedAt: base.Add(5*time.Hour + 4*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: tempItems, Path: &pathgrant.Path{Path: tempItems, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_evening_09_bookcheck", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/private/tmp/bookcheck.swift`",
			GrantedAt: base.Add(5*time.Hour + 34*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/private/tmp/bookcheck.swift", Path: &pathgrant.Path{Path: "/private/tmp/bookcheck.swift", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_10_ptest", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/private/tmp/ptest.swift`",
			GrantedAt: base.Add(5*time.Hour + 59*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/private/tmp/ptest.swift", Path: &pathgrant.Path{Path: "/private/tmp/ptest.swift", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_11_ptest2", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + ptest2 + "`",
			GrantedAt: base.Add(6*time.Hour + 52*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: ptest2, Path: &pathgrant.Path{Path: ptest2, Access: pathgrant.AccessWrite, Tree: true}},
		},
	}

	for _, g := range replay {
		gCopy := g
		if gCopy.Scope != hitl.ApprovalGrantScopeChat && gCopy.GrantedByPersonID == "" {
			gCopy.GrantedByPersonID = testutil.HostOwner().ID
		}
		_, err := h.Installation.InstallApprovalOption(t.Context(), "cp-"+gCopy.ID, hitl.ApprovalOption{
			Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &gCopy}},
		})
		testutil.FailErr(t, "install "+gCopy.ID, err)
	}

	// Verify ptest2 tree grant also covers > /tmp/ptest2/main.swift without a second grant.
	grantedRT := grantedpath.NewRuntime()
	grantedRT.SetPathGrantsSource(gate.PathGrants)
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(ptest2, "main.swift"), grantedpath.ModeWrite); !ok {
		t.Fatal("ptest2 folder grant did not cover ptest2/main.swift")
	}

	listed := listGrantsHTTP(t, h, "")
	if len(listed.Grants) != len(replay) {
		t.Fatalf("listed %d grants, want %d (one row per approval)", len(listed.Grants), len(replay))
	}
	listedIDs := make(map[string]bool, len(listed.Grants))
	var lines []string
	for _, g := range listed.Grants {
		listedIDs[g.ID] = true
		if g.ID == "grant_evening_02_open" && g.Subject.Title != hitl.HostExecutionTitle {
			t.Fatalf("execution_capability subject = %q, want %q", g.Subject.Title, hitl.HostExecutionTitle)
		}
		allows := g.Coverage
		if g.Category == wire.ApprovalGrantCategoryPath && g.Subject.Summary != "" {
			allows = fmt.Sprintf("Write · %s", g.Subject.Summary)
		}
		lines = append(lines, fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` | %s |", g.ID, g.Category, g.Subject.Title, allows, g.Scope, g.ExpiresWhen))
	}
	for _, want := range replay {
		if !listedIDs[want.ID] {
			t.Fatalf("missing expected grant %q in listed grants", want.ID)
		}
	}
	t.Logf("Saved approvals after dev-store evening replay (%d rows):\n| ID | Kind | Subject | Allows | Scope | Expiry |\n|---|---|---|---|---|---|\n%s",
		len(listed.Grants), strings.Join(lines, "\n"))
}
