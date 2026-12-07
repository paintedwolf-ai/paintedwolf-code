package app

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestBuildWiresDeferredGatePortGrantsToEnforcingRuntimes boots the real app
// via Build and verifies production wiring end-to-end without hand-wiring any
// runtime:
//   - an unsealed *settings.DeferredGate yields nothing and refuses ApplyGrant;
//   - after Build seals the gate, local_port grants applied through the built
//     app's approval gate reach the SandboxListen and SandboxLoopback runtimes
//     that Build/WireCheckpoints wired, remain isolated by direction, session,
//     and project, and disappear on RevokeGrant.
func TestBuildWiresDeferredGatePortGrantsToEnforcingRuntimes(t *testing.T) {
	// First verify an unsealed DeferredGate handle yields nothing before seal.
	unsealedStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "unsealed-approvals.yaml"))
	testutil.FailErr(t, "open unsealed approval store", err)
	_, unsealed := settings.NewGateBuilder(unsealedStore)

	if got := unsealed.PortGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed PortGrants = %+v, want empty", got)
	}
	created, err := unsealed.ApplyGrant(hitl.ApprovalGrant{
		ID:            "port-grant-unsealed",
		Title:         "before-seal",
		ChatSessionID: "chat-unsealed",
		Scope:         hitl.ApprovalGrantScopeChat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category:  hitl.ApprovalGrantCategoryLocalPort,
			Pattern:   "8765 (listen and connect)",
			LocalPort: &hitl.LocalPort{Port: 8765, Listen: true, Connect: true},
		},
	})
	testutil.FailErr(t, "ApplyGrant before seal", err)
	if created {
		t.Fatal("ApplyGrant before seal returned created=true, want false")
	}
	if got := unsealed.PortGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("PortGrants after unsealed ApplyGrant = %+v, want empty", got)
	}

	// Boot the real app as production does (matching TestBuildSucceedsWithoutMockOrProviders).
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("FIREWORKS_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	built, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = built.Close() })

	if built.Sessions == nil || built.Sessions.SandboxListen == nil || built.Sessions.SandboxLoopback == nil {
		t.Fatalf("built Sessions missing port runtimes: %+v", built.Sessions)
	}
	gateHandle := built.Sessions.ApprovalGate
	deferred, ok := gateHandle.(*settings.DeferredGate)
	if !ok {
		t.Fatalf("built Sessions.ApprovalGate = %T, want *settings.DeferredGate", gateHandle)
	}
	if !deferred.Sealed() {
		t.Fatal("expected built DeferredGate to be sealed")
	}

	listenRT := built.Sessions.SandboxListen
	loopbackRT := built.Sessions.SandboxLoopback

	type spec struct {
		name  string
		lp    hitl.LocalPort
		scope hitl.ApprovalGrantScope
	}
	cases := []spec{
		{name: "chat_listen_specific", lp: hitl.LocalPort{Port: 8765, Listen: true}, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_connect_specific", lp: hitl.LocalPort{Port: 9001, Connect: true}, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_both_specific", lp: hitl.LocalPort{Port: 3000, Listen: true, Connect: true}, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_listen_any", lp: hitl.LocalPort{AnyPort: true, Listen: true}, scope: hitl.ApprovalGrantScopeChat},
		{name: "project_both_specific", lp: hitl.LocalPort{Port: 5173, Listen: true, Connect: true}, scope: hitl.ApprovalGrantScopeProject},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := fmt.Sprintf("chat-port-%d", i)
			projectID := fmt.Sprintf("proj-port-%d", i)
			otherSession := fmt.Sprintf("chat-port-other-%d", i)
			otherProject := fmt.Sprintf("proj-port-other-%d", i)

			lpCopy := tc.lp
			grantID := fmt.Sprintf("deferred-port-grant-%d", i)
			grant := hitl.ApprovalGrant{
				ID:    grantID,
				Title: tc.name,
				Scope: tc.scope,
				Predicate: hitl.ApprovalGrantPredicate{
					Category:  hitl.ApprovalGrantCategoryLocalPort,
					Pattern:   lpCopy.Pattern(),
					LocalPort: &lpCopy,
				},
			}
			if tc.scope == hitl.ApprovalGrantScopeChat {
				grant.ChatSessionID = sessionID
			} else {
				grant.ProjectID = projectID
				grant.GrantedByPersonID = "person-1"
			}

			created, err := gateHandle.ApplyGrant(grant)
			testutil.FailErr(t, "ApplyGrant", err)
			if !created {
				t.Fatalf("ApplyGrant(%s) created=false, want true", grantID)
			}

			var wantPorts []uint16
			if !tc.lp.AnyPort {
				wantPorts = []uint16{uint16(tc.lp.Port)}
			}

			lOk, lPorts := listenRT.SessionPortsForProject(sessionID, projectID)
			if lOk != tc.lp.Listen || (tc.lp.Listen && !slices.Equal(lPorts, wantPorts)) {
				t.Fatalf("listenRT(%s,%s) = (%v, %v), want (%v, %v)", sessionID, projectID, lOk, lPorts, tc.lp.Listen, wantPorts)
			}
			cOk, cPorts := loopbackRT.SessionPortsForProject(sessionID, projectID)
			if cOk != tc.lp.Connect || (tc.lp.Connect && !slices.Equal(cPorts, wantPorts)) {
				t.Fatalf("loopbackRT(%s,%s) = (%v, %v), want (%v, %v)", sessionID, projectID, cOk, cPorts, tc.lp.Connect, wantPorts)
			}

			// Other session/project must not see the grant.
			if ok, ports := listenRT.SessionPortsForProject(otherSession, otherProject); ok {
				t.Fatalf("other scope unexpectedly saw listen ports %v", ports)
			}
			if ok, ports := loopbackRT.SessionPortsForProject(otherSession, otherProject); ok {
				t.Fatalf("other scope unexpectedly saw connect ports %v", ports)
			}

			// Revoking through the built app's approval gate removes access from both consumers.
			found, err := gateHandle.RevokeGrant(grantID)
			testutil.FailErr(t, "RevokeGrant", err)
			if !found {
				t.Fatalf("RevokeGrant(%s) found=false, want true", grantID)
			}
			if ok, ports := listenRT.SessionPortsForProject(sessionID, projectID); ok {
				t.Fatalf("listenRT still authorized %v after RevokeGrant", ports)
			}
			if ok, ports := loopbackRT.SessionPortsForProject(sessionID, projectID); ok {
				t.Fatalf("loopbackRT still authorized %v after RevokeGrant", ports)
			}
		})
	}
}
