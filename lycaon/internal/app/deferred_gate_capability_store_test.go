package app

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// TestAppBuildDeferredGateCapabilityGrantStoreWiring boots the real app via
// app.Build and verifies that the production *settings.DeferredGate handle
// exposes hitl.CapabilityGrantStore to the built app's capabilityadmin handler:
//   - an unsealed *settings.DeferredGate yields nothing and refuses mutations;
//   - after app.Build seals the gate, grants applied through ApplyGrant on the
//     built app's gate handle are found and revoked by id through the built
//     app's capabilityadmin handler, and RestoreUnavailableSocketIntent finds
//     existing grants and restores saved socket intents through the same handle.
func TestAppBuildDeferredGateCapabilityGrantStoreWiring(t *testing.T) {
	// 1. Unsealed *settings.DeferredGate yields nothing and refuses mutations.
	unsealed := settings.NewDeferredGate()
	lease := hitl.DirectIPLease{
		ActionDigest:          "act-unsealed",
		RequestDigest:         "req-unsealed",
		ConfinementDigest:     "conf-unsealed",
		ChatConfinementDigest: "roots:direct-unsealed",
	}
	if got := unsealed.ListGrants("chat-unsealed"); len(got) != 0 {
		t.Fatalf("unsealed ListGrants = %+v, want empty", got)
	}
	if _, found := unsealed.FindGrantByID("grant_unsealed"); found {
		t.Fatal("unsealed FindGrantByID unexpectedly found a grant")
	}
	if unsealed.HasOnceGrant("any-key") {
		t.Fatal("unsealed HasOnceGrant returned true")
	}
	if unsealed.ControlPlanePermit(confine.ControlPlaneInvocation{}, confine.ControlPlaneAccessBinding{}, "d") != nil {
		t.Fatal("unsealed ControlPlanePermit returned non-nil")
	}
	if unsealed.RestoreUnavailableSocketGrant(hitl.ApprovalGrant{ID: "grant_unsealed", ChatSessionID: "chat-unsealed"}) {
		t.Fatal("unsealed RestoreUnavailableSocketGrant returned true")
	}
	if created, err := unsealed.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant_unsealed",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-unsealed",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryDirectIP,
			Pattern:  lease.ChatConfinementDigest,
			DirectIP: &hitl.DirectIPSubject{Lease: lease},
		},
	}); err != nil || created {
		t.Fatalf("unsealed ApplyGrant = (%v, %v), want (false, nil)", created, err)
	}

	// 2. Boot the real app via app.Build.
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	built, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = built.Close() })

	admin := &built.Server.Admin.Capabilities
	gateHandle := admin.Installation.Gate
	if _, ok := gateHandle.(*settings.DeferredGate); !ok {
		t.Fatalf("built app Gate = %T, want *settings.DeferredGate", gateHandle)
	}
	capStore, ok := gateHandle.(hitl.CapabilityGrantStore)
	if !ok {
		t.Fatalf("built app Gate (%T) does not implement hitl.CapabilityGrantStore", gateHandle)
	}

	// 3. Apply a direct-IP grant via ApplyGrant, then revoke by id through built capabilityadmin.
	created, err := gateHandle.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant_app_dip",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-app-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryDirectIP,
			Pattern:  lease.ChatConfinementDigest,
			DirectIP: &hitl.DirectIPSubject{Lease: lease},
		},
	})
	testutil.FailErr(t, "ApplyGrant direct_ip", err)
	if !created {
		t.Fatal("ApplyGrant(grant_app_dip) created=false, want true")
	}
	if _, found := capStore.FindGrantByID("grant_app_dip"); !found {
		t.Fatal("FindGrantByID did not find grant_app_dip through built app DeferredGate")
	}

	revokeReq := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_app_dip"]}`))
	revokeReq.Header.Set("Content-Type", "application/json")
	revokeResp := httptest.NewRecorder()
	admin.Grants.HandleRevokeApprovalGrants(revokeResp, revokeReq)
	var revokeBody wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode revoke response", json.Unmarshal(revokeResp.Body.Bytes(), &revokeBody))
	if revokeResp.Code != http.StatusOK || len(revokeBody.Results) != 1 || !revokeBody.Results[0].Revoked {
		t.Fatalf("built capabilityadmin revoke = %d %s", revokeResp.Code, revokeResp.Body.String())
	}
	if _, found := capStore.FindGrantByID("grant_app_dip"); found {
		t.Fatal("FindGrantByID still found grant_app_dip after built capabilityadmin revoke")
	}
	if got := gateHandle.ListGrants("chat-app-1"); len(got) != 0 {
		t.Fatalf("ListGrants after revoke = %+v, want empty", got)
	}

	// 4. Apply a socket grant via ApplyGrant; restoring a saved socket intent with the
	//    same ID for another chat must find the existing grant via DeferredGate and refuse;
	//    revoking through built capabilityadmin removes it; restoring a new intent succeeds.
	sockRoot, err := os.MkdirTemp("/tmp", "ag-") //nolint:usetesting // Kernel Unix socket paths are bounded.
	testutil.FailErr(t, "socket tempdir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockRoot) })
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
		ID:            "grant_app_sock",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-app-1",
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
		t.Fatal("ApplyGrant(grant_app_sock) created=false, want true")
	}
	owner.Close()

	// Cross-chat restore must find the existing grant in chat-app-1 via DeferredGate.FindGrantByID.
	crossChatGrant := sockDomainGrant
	crossChatGrant.ChatSessionID = "chat-app-other"
	err = admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID:            "grant_app_sock",
		ChatSessionID: "chat-app-other",
		CheckpointID:  "cp-restore",
		Delta:         hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGenericGrant, Grant: &crossChatGrant},
	})
	if !errors.Is(err, capabilityadmin.ErrSocketIntentAnotherChat) {
		t.Fatalf("cross-chat RestoreUnavailableSocketIntent err = %v, want %v", err, capabilityadmin.ErrSocketIntentAnotherChat)
	}
	if held, found := capStore.FindGrantByID("grant_app_sock"); !found || held.ChatSessionID != "chat-app-1" {
		t.Fatalf("grant_app_sock after refused cross-chat restore: found=%v chat=%q, want chat-app-1", found, held.ChatSessionID)
	}
	if otherGrants := capStore.ListGrants("chat-app-other"); len(otherGrants) != 0 {
		t.Fatalf("chat-app-other received unexpected grants after refused cross-chat restore: %+v", otherGrants)
	}

	// Revoke the socket grant through built capabilityadmin.
	sockRevokeReq := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_app_sock"]}`))
	sockRevokeReq.Header.Set("Content-Type", "application/json")
	sockRevokeResp := httptest.NewRecorder()
	admin.Grants.HandleRevokeApprovalGrants(sockRevokeResp, sockRevokeReq)
	var sockRevokeBody wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode socket revoke", json.Unmarshal(sockRevokeResp.Body.Bytes(), &sockRevokeBody))
	if sockRevokeResp.Code != http.StatusOK || len(sockRevokeBody.Results) != 1 || !sockRevokeBody.Results[0].Revoked {
		t.Fatalf("built capabilityadmin socket revoke = %d %s", sockRevokeResp.Code, sockRevokeResp.Body.String())
	}
	if _, found := capStore.FindGrantByID("grant_app_sock"); found {
		t.Fatal("socket grant still present after built capabilityadmin revoke")
	}

	// Restore a saved socket intent through built capabilityadmin and verify DeferredGate stores it.
	restoredGrant := sockDomainGrant
	restoredGrant.ID = "grant_app_restored"
	restoredGrant.ChatSessionID = "chat-app-2"
	testutil.FailErr(t, "RestoreUnavailableSocketIntent", admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID:            "grant_app_restored",
		ChatSessionID: "chat-app-2",
		CheckpointID:  "cp-restore-2",
		Delta:         hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGenericGrant, Grant: &restoredGrant},
	}))
	foundGrant, found := capStore.FindGrantByID("grant_app_restored")
	if !found || foundGrant.ChatSessionID != "chat-app-2" {
		t.Fatalf("restored socket intent not found through built DeferredGate: found=%v grant=%+v", found, foundGrant)
	}
}
