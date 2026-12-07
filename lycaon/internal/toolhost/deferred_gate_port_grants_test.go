package toolhost_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
)

// TestDeferredGatePortGrantsReachEnforcingRuntimes verifies the production
// construction path (toolhost.NewRuntime -> *settings.DeferredGate -> SealApprovalGate):
//   - before sealing, PortGrants yields nothing and ApplyGrant is a no-op;
//   - after sealing, local_port grants installed via ApplyGrant on the
//     DeferredGate handle are immediately observed by the listen and loopback
//     enforcing runtimes, isolated by direction and scope, and removed on RevokeGrant.
func TestDeferredGatePortGrantsReachEnforcingRuntimes(t *testing.T) {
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
	portSource, ok := gateHandle.(hitl.PortGrantReader)
	if !ok {
		t.Fatalf("ApprovalGate() (%T) does not implement hitl.PortGrantReader", gateHandle)
	}

	// Wire enforcing consumers before sealing, matching app/sessions/checkpoints.go boot order.
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(portSource.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	loopbackRT.SetPortGrantsSource(portSource.PortGrants, approvalstate.PortDirectionConnect)

	// Unsealed handle must yield nothing and refuse to record grants.
	if got := portSource.PortGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed PortGrants = %+v, want empty", got)
	}
	if ok, ports := listenRT.SessionPortsForProject("chat-unsealed", "proj-1"); ok || len(ports) != 0 {
		t.Fatalf("unsealed listenRT.SessionPortsForProject = (%v, %v), want (false, nil)", ok, ports)
	}
	if ok, ports := loopbackRT.SessionPortsForProject("chat-unsealed", "proj-1"); ok || len(ports) != 0 {
		t.Fatalf("unsealed loopbackRT.SessionPortsForProject = (%v, %v), want (false, nil)", ok, ports)
	}
	created, err := gateHandle.ApplyGrant(hitl.ApprovalGrant{
		ID:            "port-grant-unsealed",
		Title:         "unsealed local port",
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
	if got := portSource.PortGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("PortGrants after unsealed ApplyGrant = %+v, want empty", got)
	}

	// Seal the gate just as app/build_server.go does at the end of startup.
	rt.Authority.SealApprovalGate()
	if !rt.Authority.ApprovalGateSealed() {
		t.Fatal("expected ApprovalGateSealed() == true after SealApprovalGate")
	}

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

			// Revoking through the DeferredGate handle removes access from both consumers.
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
