package capabilityadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// TestRevokeApprovalRemovesEveryProjection verifies I8 for every capability kind:
// one approval installs one grant, listed once, and revocation removes authority
// at its enforcement point (path, local_port, socket, direct_ip, host).
func TestRevokeApprovalRemovesEveryProjection(t *testing.T) {
	for _, category := range []string{
		hitl.ApprovalGrantCategoryPath,
		hitl.ApprovalGrantCategoryLocalPort,
		hitl.ApprovalGrantCategorySocketPath,
		hitl.ApprovalGrantCategoryDirectIP,
		hitl.ApprovalGrantCategoryHost,
	} {
		t.Run(category, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "create approval store", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
			t.Cleanup(gate.Close)
			handler := New(&httpio.Responder{}, withHost(t, Deps{
				Settings: &settings.Service{Approvals: store}, Gate: gate,
			}))
			s := &handler

			// Views over the ONE gate store.
			grantedRT := grantedpath.NewRuntime()
			grantedRT.SetPathGrantsSource(gate.PathGrants)
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(gate.PathGrants, pathgrant.AccessWrite)
			listenRT := approvalstate.NewSandboxPortGrantRuntime()
			listenRT.SetPortGrantsSource(gate.PortGrants, approvalstate.PortDirectionListen)
			socketsRT := approvalstate.NewSocketCapabilityRuntime(gate)
			directIPRT := approvalstate.NewDirectIPCapabilityRuntime(gate)

			path := pathgrant.Canonical(filepath.Join(t.TempDir(), "outside"))
			lease := hitl.DirectIPLease{
				ActionDigest: "action", RequestDigest: "request", ConfinementDigest: "confinement",
				ChatConfinementDigest: "roots:direct",
			}
			hostAction := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "network", Args: map[string]any{"host": "api.example.test"}},
				Scope:      hitl.ActionScope{SessionID: "chat-a", RootSessionID: "chat-a"},
			}

			var socket confine.SocketGrant
			var owner *socketref.Lease
			grant := hitl.ApprovalGrant{
				ID: "grant_shared", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-a",
			}
			switch category {
			case hitl.ApprovalGrantCategoryPath:
				grant.Predicate = hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath, Pattern: path,
					Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessWrite, Tree: true},
				}
			case hitl.ApprovalGrantCategoryLocalPort:
				grant.Predicate = hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "19001 (listen)",
					LocalPort: &hitl.LocalPort{Port: 19001, Listen: true},
				}
			case hitl.ApprovalGrantCategorySocketPath:
				root, err := os.MkdirTemp("/tmp", "rv-") //nolint:usetesting // Kernel Unix socket addresses are bounded.
				testutil.FailErr(t, "revocation socket directory", err)
				t.Cleanup(func() { _ = os.RemoveAll(root) })
				t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
				sockPath := filepath.Join(root, "service")
				listener, err := net.Listen("unix", sockPath)
				testutil.FailErr(t, "revocation listener", err)
				t.Cleanup(func() { _ = listener.Close() })
				socket, err = confine.ResolveSocketRequest(sockPath)
				testutil.FailErr(t, "revocation socket target", err)
				owner, err = socketref.Capture(sockPath)
				testutil.FailErr(t, "revocation reference", err)
				t.Cleanup(owner.Close)
				socket.Binding = owner.Binding()
				grant.ApprovedPath = socket.ApprovedPath
				grant.ResolvedPath = socket.ResolvedPath
				grant.Binding = socket.Binding
				grant.Predicate = hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategorySocketPath, Pattern: socket.ApprovedPath,
					Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{
						ApprovedPath: socket.ApprovedPath, ResolvedPath: socket.ResolvedPath, Binding: socket.Binding,
					}}},
				}
			case hitl.ApprovalGrantCategoryDirectIP:
				grant.Predicate = hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: lease.ChatConfinementDigest,
					DirectIP: &hitl.DirectIPSubject{Lease: lease},
				}
			case hitl.ApprovalGrantCategoryHost:
				hs := hitl.HostSubjectFromPattern("*.example.test")
				grant.Witness = hitl.BoundaryWitness(hostAction.Execution.Contained)
				grant.Predicate = hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryHost, Pattern: "*.example.test",
					Host: &hs,
				}
			}
			option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{
				{Kind: hitl.AuthorityGenericGrant, Grant: &grant},
			}}
			_, err = s.Installation.InstallApprovalOption(t.Context(), "checkpoint-a", option)
			testutil.FailErr(t, "install grant", err)
			if owner != nil {
				owner.Close()
			}

			// Listed exactly once in Saved approvals.
			listed := s.Inventory.approvalGrants("chat-a")
			if len(listed) != 1 || listed[0].ID != "grant_shared" {
				t.Fatalf("listed grants before revoke = %+v, want 1 grant_shared", listed)
			}

			// Enforcement point sees authority before revoke.
			switch category {
			case hitl.ApprovalGrantCategoryPath:
				if _, ok := grantedRT.Covers("chat-a", "", path, grantedpath.ModeWrite); !ok {
					t.Fatal("path enforcement missing before revoke")
				}
				if len(writeRT.SessionWriteRoots("chat-a", "")) != 1 {
					t.Fatal("write root view missing before revoke")
				}
			case hitl.ApprovalGrantCategoryLocalPort:
				ok, ports := listenRT.SessionPorts("chat-a")
				if !ok || len(ports) != 1 || ports[0] != 19001 {
					t.Fatalf("port enforcement = (%v, %v), want (true, [19001])", ok, ports)
				}
			case hitl.ApprovalGrantCategorySocketPath:
				if len(socketsRT.AppliedGrants("chat-a")) != 1 {
					t.Fatal("socket enforcement missing before revoke")
				}
			case hitl.ApprovalGrantCategoryDirectIP:
				if !directIPRT.LeaseCovers("chat-a", lease) {
					t.Fatal("direct-IP enforcement missing before revoke")
				}
			case hitl.ApprovalGrantCategoryHost:
				if !gate.GrantCovers(hostAction) {
					t.Fatal("host egress enforcement missing before revoke")
				}
			}

			// Revoke via HTTP handler.
			req := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_shared"]}`))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			s.Grants.HandleRevokeApprovalGrants(response, req)
			var result wire.RevokeApprovalGrantsResponse
			testutil.FailErr(t, "decode revoke", json.Unmarshal(response.Body.Bytes(), &result))
			if response.Code != http.StatusOK || len(result.Results) != 1 || !result.Results[0].Revoked {
				t.Fatalf("revoke status %d: %s", response.Code, response.Body.String())
			}

			// Listed zero times after revoke, and enforcement point refuses.
			if len(s.Inventory.approvalGrants("chat-a")) != 0 {
				t.Fatal("one revocation left the grant listed")
			}
			switch category {
			case hitl.ApprovalGrantCategoryPath:
				if _, ok := grantedRT.Covers("chat-a", "", path, grantedpath.ModeWrite); ok {
					t.Fatal("path enforcement active after revoke")
				}
				if len(writeRT.SessionWriteRoots("chat-a", "")) != 0 {
					t.Fatal("write root view active after revoke")
				}
			case hitl.ApprovalGrantCategoryLocalPort:
				if ok, _ := listenRT.SessionPorts("chat-a"); ok {
					t.Fatal("port enforcement active after revoke")
				}
			case hitl.ApprovalGrantCategorySocketPath:
				if len(socketsRT.AppliedGrants("chat-a")) != 0 {
					t.Fatal("socket enforcement active after revoke")
				}
				borrowed, err := socket.Binding.Acquire()
				if !errors.Is(err, socketref.ErrUnbound) {
					if borrowed != nil {
						borrowed.Close()
					}
					t.Fatalf("revocation retained socket object: %v", err)
				}
			case hitl.ApprovalGrantCategoryDirectIP:
				if directIPRT.LeaseCovers("chat-a", lease) {
					t.Fatal("direct-IP enforcement active after revoke")
				}
			case hitl.ApprovalGrantCategoryHost:
				if gate.GrantCovers(hostAction) {
					t.Fatal("host egress enforcement active after revoke")
				}
			}
		})
	}
}

// fakeChatGrantLedger stands in for the durable chat-grant rows.
type fakeChatGrantLedger struct{ ids map[string]bool }

func (f *fakeChatGrantLedger) ForgetChatGrant(_ context.Context, id string) (bool, error) {
	present := f.ids[id]
	delete(f.ids, id)
	return present, nil
}

// A revoke removes the durable row so a restart cannot restore it, including
// when the runtime already dropped the grant.
func TestRevokeForgetsTheDurableChatGrant(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	ledger := &fakeChatGrantLedger{ids: map[string]bool{"grant_recorded": true, "quiet_recorded": true}}
	handler := New(&httpio.Responder{}, withHost(t, Deps{
		Settings: &settings.Service{Approvals: store}, Gate: settings.NewRuleApprovalGate(store, settingstest.EmptySources()),
		Authority: Authority{ChatGrants: ledger},
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke",
		strings.NewReader(`{"ids":["grant_recorded","quiet_recorded","grant_missing"]}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.Grants.HandleRevokeApprovalGrants(response, req)
	var result wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode revoke", json.Unmarshal(response.Body.Bytes(), &result))
	if len(result.Results) != 3 || !result.Results[0].Revoked || !result.Results[1].Revoked || result.Results[2].Revoked {
		t.Fatalf("revoke results = %+v", result.Results)
	}
	if len(ledger.ids) != 0 {
		t.Fatalf("durable rows left after revoke: %v", ledger.ids)
	}
}

// withHost supplies the host services New requires that a test leaves unset.
func withHost(t *testing.T, deps Deps) Deps {
	t.Helper()
	fill := apitestdeps.Deps{ApprovalDecisions: deps.ApprovalDecisions, ApprovalGate: deps.Gate, Settings: deps.Settings, Checkpoints: deps.Checkpoints, Projects: deps.Projects, Store: deps.Store}
	apitestdeps.Fill(t, &fill)
	deps.Checkpoints, deps.Projects, deps.Store = fill.Checkpoints, fill.Projects, fill.Store
	deps.ApprovalDecisions, deps.Gate, deps.Settings = fill.ApprovalDecisions, fill.ApprovalGate, fill.Settings
	return deps
}

// TestControlPlaneOnceGrantI8 verifies I8 for control_plane once-grants:
// one approval installs one once-grant in the unified gate store (never listed
// in Saved approvals), enforcement succeeds once and refuses a second use, and
// revocation removes authority at the enforcement point.
func TestControlPlaneOnceGrantI8(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", stateDir)
	target := filepath.Join(stateDir, "authority")
	testutil.FailErr(t, "seed control-plane target", os.WriteFile(target, []byte("cp-data"), 0o600))
	binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "capture control-plane read binding", err)

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(gate.Close)
	handler := New(&httpio.Responder{}, withHost(t, Deps{
		Settings: &settings.Service{Approvals: store}, Gate: gate,
	}))
	cpView := approvalstate.NewSandboxPathGrantRuntime()
	cpView.SetGrantStore(gate)

	identity := confine.ControlPlaneInvocation{
		ProjectID: "proj-cp", SessionID: "chat-cp", ToolCallID: "call-1", ExecutionID: "exec-1", NativeRead: true,
	}
	delta := hitl.ControlPlaneOnceGrantDelta(identity, "cp-action-digest", binding)
	option := hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{delta}}

	// 1. One approval -> one once-grant, never listed in Saved approvals, consumed once at enforcement point.
	_, err = handler.Installation.InstallApprovalOption(t.Context(), "checkpoint-cp-1", option)
	testutil.FailErr(t, "install control-plane once grant", err)
	if listed := handler.Inventory.approvalGrants("chat-cp"); len(listed) != 0 {
		t.Fatalf("once control-plane grant leaked into Saved approvals: %+v", listed)
	}
	permit := cpView.ControlPlaneAccess(identity, binding, "cp-action-digest")
	if permit == nil {
		t.Fatal("control-plane enforcement missing after approval")
	}
	f, err := permit.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{})
	testutil.FailErr(t, "first control-plane OpenNativeRead", err)
	_ = f.Close()
	if f2, err := permit.OpenNativeRead(identity, target, confine.ControlPlaneAccessScope{}); err == nil {
		_ = f2.Close()
		t.Fatal("control-plane once grant allowed a second consumption")
	}

	// 2. Revocation removes authority at the enforcement point before consumption.
	identity2 := confine.ControlPlaneInvocation{
		ProjectID: "proj-cp", SessionID: "chat-cp", ToolCallID: "call-2", ExecutionID: "exec-2", NativeRead: true,
	}
	delta2 := hitl.ControlPlaneOnceGrantDelta(identity2, "cp-action-digest-2", binding)
	rollback, err := handler.Installation.InstallApprovalOption(t.Context(), "checkpoint-cp-2", hitl.ApprovalOption{
		Authority: []hitl.ApprovalAuthorityDelta{delta2},
	})
	testutil.FailErr(t, "install second control-plane once grant", err)
	held := cpView.ControlPlaneAccess(identity2, binding, "cp-action-digest-2")
	if held == nil {
		t.Fatal("second control-plane enforcement missing before revocation")
	}
	rollback()
	if cpView.ControlPlaneAccess(identity2, binding, "cp-action-digest-2") != nil {
		t.Fatal("control-plane enforcement lookup remained active after revocation")
	}
	if f3, err := held.OpenNativeRead(identity2, target, confine.ControlPlaneAccessScope{}); err == nil {
		_ = f3.Close()
		t.Fatal("revoked control-plane permit still opened target")
	}
}
