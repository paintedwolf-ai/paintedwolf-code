package toolhost_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// TestDeferredGateCapabilityGrantStoreProductionWiring verifies the production
// construction path (toolhost.NewRuntime -> *settings.DeferredGate -> SealApprovalGate):
//   - before sealing, every hitl.CapabilityGrantStore method yields nothing / no-op;
//   - after sealing, grants installed via ApplyGrant on the DeferredGate handle are
//     seen by enforcing views, revoking by id through capabilityadmin removes the
//     grant, restoring a saved socket intent sees an existing grant and stores new
//     intent, and ReleaseSessionRun clears once-grants.
func TestDeferredGateCapabilityGrantStoreProductionWiring(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: configlayout.FindModuleRoot(),
		Catalog:    extpackstest.StockCatalog(t),
		Approvals:  store,
	})
	testutil.FailErr(t, "build toolhost runtime", err)

	gateHandle := rt.Authority.ApprovalGate()
	if _, ok := gateHandle.(*settings.DeferredGate); !ok {
		t.Fatalf("ApprovalGate() = %T, want *settings.DeferredGate", gateHandle)
	}
	capStore, ok := gateHandle.(hitl.CapabilityGrantStore)
	if !ok {
		t.Fatalf("ApprovalGate() (%T) does not implement hitl.CapabilityGrantStore", gateHandle)
	}

	// Wire enforcing views and capabilityadmin BEFORE sealing, matching startup order.
	socketsRT := approvalstate.NewSocketCapabilityRuntime(capStore)
	t.Cleanup(socketsRT.Close)
	directIPRT := approvalstate.NewDirectIPCapabilityRuntime(capStore)

	fill := apitestdeps.Deps{
		ApprovalGate: gateHandle,
		Settings:     &settings.Service{Approvals: store},
	}
	apitestdeps.Fill(t, &fill)
	admin := capabilityadmin.New(&httpio.Responder{}, capabilityadmin.Deps{
		Gate:              gateHandle,
		Settings:          fill.Settings,
		Checkpoints:       fill.Checkpoints,
		Projects:          fill.Projects,
		Store:             fill.Store,
		ApprovalDecisions: fill.ApprovalDecisions,
	})

	// Unsealed handle must yield nothing and refuse mutations.
	lease := hitl.DirectIPLease{
		ActionDigest:          "act-unsealed",
		RequestDigest:         "req-unsealed",
		ConfinementDigest:     "conf-unsealed",
		ChatConfinementDigest: "roots:direct-unsealed",
	}
	if got := capStore.ListGrants("chat-unsealed"); len(got) != 0 {
		t.Fatalf("unsealed ListGrants = %+v, want empty", got)
	}
	if _, found := capStore.FindGrantByID("grant_unsealed"); found {
		t.Fatal("unsealed FindGrantByID unexpectedly found a grant")
	}
	if capStore.HasOnceGrant("any-key") {
		t.Fatal("unsealed HasOnceGrant returned true")
	}
	if capStore.ControlPlanePermit(confine.ControlPlaneInvocation{}, confine.ControlPlaneAccessBinding{}, "d") != nil {
		t.Fatal("unsealed ControlPlanePermit returned non-nil")
	}
	if capStore.RestoreUnavailableSocketGrant(hitl.ApprovalGrant{ID: "grant_unsealed", ChatSessionID: "chat-unsealed"}) {
		t.Fatal("unsealed RestoreUnavailableSocketGrant returned true")
	}
	created, err := gateHandle.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant_unsealed",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-unsealed",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryDirectIP,
			Pattern:  lease.ChatConfinementDigest,
			DirectIP: &hitl.DirectIPSubject{Lease: lease},
		},
	})
	testutil.FailErr(t, "ApplyGrant before seal", err)
	if created || directIPRT.LeaseCovers("chat-unsealed", lease) {
		t.Fatalf("unsealed ApplyGrant took effect: created=%v covers=%v", created, directIPRT.LeaseCovers("chat-unsealed", lease))
	}

	// Seal the gate just as app/build_server.go does at the end of startup.
	rt.Authority.SealApprovalGate()
	if !rt.Authority.ApprovalGateSealed() {
		t.Fatal("expected ApprovalGateSealed() == true after SealApprovalGate")
	}

	// 1. Apply a direct-IP grant through ApplyGrant, then revoke by id through capabilityadmin.
	created, err = gateHandle.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant_deferred_dip",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryDirectIP,
			Pattern:  lease.ChatConfinementDigest,
			DirectIP: &hitl.DirectIPSubject{Lease: lease},
		},
	})
	testutil.FailErr(t, "ApplyGrant direct_ip", err)
	if !created {
		t.Fatal("ApplyGrant(grant_deferred_dip) created=false, want true")
	}
	if !directIPRT.LeaseCovers("chat-1", lease) {
		t.Fatal("directIPRT did not see grant installed through DeferredGate")
	}

	revokeReq := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_deferred_dip"]}`))
	revokeReq.Header.Set("Content-Type", "application/json")
	revokeResp := httptest.NewRecorder()
	admin.Grants.HandleRevokeApprovalGrants(revokeResp, revokeReq)
	var revokeBody wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode revoke response", json.Unmarshal(revokeResp.Body.Bytes(), &revokeBody))
	if revokeResp.Code != http.StatusOK || len(revokeBody.Results) != 1 || !revokeBody.Results[0].Revoked {
		t.Fatalf("capabilityadmin revoke = %d %s", revokeResp.Code, revokeResp.Body.String())
	}
	if directIPRT.LeaseCovers("chat-1", lease) {
		t.Fatal("direct-IP grant remained active after capabilityadmin revoke")
	}
	if _, found := capStore.FindGrantByID("grant_deferred_dip"); found {
		t.Fatal("FindGrantByID still found revoked grant")
	}

	// 2. Apply a socket grant through ApplyGrant; restoring a saved socket intent with the
	//    same ID for another chat must find the existing grant and refuse, then revoking
	//    through capabilityadmin removes it, and restoring a new saved intent succeeds.
	sockRoot, err := os.MkdirTemp("/tmp", "dg-") //nolint:usetesting // Kernel Unix socket paths are bounded.
	testutil.FailErr(t, "socket tempdir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockRoot) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(sockRoot, "state"))
	sockPath := filepath.Join(sockRoot, "svc.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = ln.Close() })
	sockGrant, err := confine.ResolveSocketRequest(sockPath)
	testutil.FailErr(t, "resolve socket", err)
	owner, err := socketref.Capture(sockPath)
	testutil.FailErr(t, "capture socket", err)
	t.Cleanup(owner.Close)
	sockGrant.Binding = owner.Binding()
	target := hitl.ApprovalSocketTarget{
		ApprovedPath: sockGrant.ApprovedPath,
		ResolvedPath: sockGrant.ResolvedPath,
		Binding:      sockGrant.Binding,
	}
	sockDomainGrant := hitl.ApprovalGrant{
		ID:            "grant_deferred_sock",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		ApprovedPath:  target.ApprovedPath,
		ResolvedPath:  target.ResolvedPath,
		Binding:       target.Binding,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategorySocketPath,
			Pattern:  target.ApprovedPath,
			Socket:   &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}},
		},
	}
	created, err = gateHandle.ApplyGrant(sockDomainGrant)
	testutil.FailErr(t, "ApplyGrant socket", err)
	if !created {
		t.Fatal("ApplyGrant(grant_deferred_sock) created=false, want true")
	}
	owner.Close()
	if applied := socketsRT.AppliedGrants("chat-1"); len(applied) != 1 {
		t.Fatalf("socketsRT.AppliedGrants = %+v, want 1", applied)
	}

	// Restoring a saved socket intent with the same ID for a different chat must see
	// the existing grant via DeferredGate.FindGrantByID and reject it.
	crossChatGrant := sockDomainGrant
	crossChatGrant.ChatSessionID = "chat-other"
	err = admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID:            "grant_deferred_sock",
		ChatSessionID: "chat-other",
		CheckpointID:  "cp-restore",
		Delta:         hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGenericGrant, Grant: &crossChatGrant},
	})
	if err == nil || !strings.Contains(err.Error(), "another chat") {
		t.Fatalf("cross-chat RestoreUnavailableSocketIntent err = %v, want belongs to another chat", err)
	}

	// Revoke the socket grant through capabilityadmin.
	sockRevokeReq := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_deferred_sock"]}`))
	sockRevokeReq.Header.Set("Content-Type", "application/json")
	sockRevokeResp := httptest.NewRecorder()
	admin.Grants.HandleRevokeApprovalGrants(sockRevokeResp, sockRevokeReq)
	var sockRevokeBody wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode socket revoke", json.Unmarshal(sockRevokeResp.Body.Bytes(), &sockRevokeBody))
	if sockRevokeResp.Code != http.StatusOK || len(sockRevokeBody.Results) != 1 || !sockRevokeBody.Results[0].Revoked {
		t.Fatalf("capabilityadmin socket revoke = %d %s", sockRevokeResp.Code, sockRevokeResp.Body.String())
	}
	if applied := socketsRT.AppliedGrants("chat-1"); len(applied) != 0 {
		t.Fatalf("socket grant remained active after capabilityadmin revoke: %+v", applied)
	}

	// Restore a new saved socket intent through capabilityadmin and verify DeferredGate stores it.
	restoredGrant := sockDomainGrant
	restoredGrant.ID = "grant_restored_sock"
	restoredGrant.ChatSessionID = "chat-2"
	testutil.FailErr(t, "RestoreUnavailableSocketIntent", admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID:            "grant_restored_sock",
		ChatSessionID: "chat-2",
		CheckpointID:  "cp-restore-2",
		Delta:         hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGenericGrant, Grant: &restoredGrant},
	}))
	foundGrant, found := capStore.FindGrantByID("grant_restored_sock")
	if !found || foundGrant.ChatSessionID != "chat-2" {
		t.Fatalf("restored socket intent not found through DeferredGate: found=%v grant=%+v", found, foundGrant)
	}

	// 3. ReleaseSessionRun releases once-grants through DeferredGate.
	ident := hitl.EffectPermitIdentity{SessionID: "chat-1", ToolCallID: "call-1", ExecutionID: "exec-1"}
	directIPRT.IssuePermit(ident, "act-once", "req-once", "conf-once")
	if !directIPRT.Authorized(ident, "act-once") {
		t.Fatal("once permit not visible through DeferredGate")
	}
	rt.Authority.ReleaseSessionRun("chat-1")
	if directIPRT.Authorized(ident, "act-once") {
		t.Fatal("ReleaseSessionRun did not clear once permit through DeferredGate")
	}
}
