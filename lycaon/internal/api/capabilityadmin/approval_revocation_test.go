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

func TestRevokeApprovalRemovesEveryProjection(t *testing.T) {
	for _, kind := range []hitl.AuthorityDeltaKind{
		hitl.AuthorityGenericGrant,
		hitl.AuthoritySocketChat, hitl.AuthorityDirectIPChat,
	} {
		t.Run(string(kind), func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "create approval store", err)
			ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
			grantedRT := grantedpath.NewRuntime()
			grantedRT.SetPathGrantsSource(ruleGate.PathGrants)
			readRT := approvalstate.NewSandboxPathGrantRuntime()
			readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
			listenRT := approvalstate.NewSandboxPortGrantRuntime()
			listenRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionListen)
			loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
			loopbackRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionConnect)
			gate := hitl.ApprovalGate(ruleGate)
			handler := New(&httpio.Responder{}, withHost(t, Deps{
				Settings: &settings.Service{Approvals: store}, Gate: gate,
				Authority: Authority{
					GrantedPaths: grantedRT,
					ReadPaths:    readRT,
					WriteRoots:   writeRT,
					Listen:       listenRT,
					Loopback:     loopbackRT,
					Sockets:      approvalstate.NewSocketCapabilityRuntime(),
					DirectIP:     approvalstate.NewDirectIPCapabilityRuntime(),
				},
			}))
			s := &handler
			path := filepath.Join(t.TempDir(), "outside")
			socket := confine.SocketGrant{ApprovedPath: path, ResolvedPath: path}
			var owner *socketref.Lease
			if kind == hitl.AuthoritySocketChat {
				root, err := os.MkdirTemp("/tmp", "rv-") //nolint:usetesting // Kernel Unix socket addresses are bounded.
				testutil.FailErr(t, "revocation socket directory", err)
				t.Cleanup(func() { _ = os.RemoveAll(root) })
				t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
				path = filepath.Join(root, "service")
				listener, err := net.Listen("unix", path)
				testutil.FailErr(t, "revocation listener", err)
				t.Cleanup(func() { _ = listener.Close() })
				socket, err = confine.ResolveSocketRequest(path)
				testutil.FailErr(t, "revocation socket target", err)
				owner, err = socketref.Capture(path)
				testutil.FailErr(t, "revocation reference", err)
				t.Cleanup(owner.Close)
				socket.Binding = owner.Binding()
			}
			grant := hitl.ApprovalGrant{
				ID: "grant_shared", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-a",
				Predicate: hitl.ApprovalGrantPredicate{Category: "path", Pattern: path, Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessWrite, Tree: true}},
			}
			var option hitl.ApprovalOption
			if kind == hitl.AuthorityGenericGrant {
				option = hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{
					{Kind: hitl.AuthorityGenericGrant, Grant: &grant},
				}}
			} else {
				delta := hitl.ApprovalAuthorityDelta{
					Kind: kind, Grant: &grant, ChatSessionID: "chat-a",
					ListenPorts: []uint16{19001}, ConnectPorts: []uint16{19002},
					Sockets:       []hitl.ApprovalSocketTarget{{ApprovedPath: socket.ApprovedPath, ResolvedPath: socket.ResolvedPath, Binding: socket.Binding}},
					DirectIPLease: &hitl.DirectIPLease{ActionDigest: "action", RequestDigest: "request", ConfinementDigest: "confinement"},
				}
				nonPathGrant := hitl.ApprovalGrant{
					ID: "grant_shared", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-a",
					Predicate: hitl.ApprovalGrantPredicate{Category: "host", Pattern: "example.test"},
				}
				option = hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{
					{Kind: hitl.AuthorityGenericGrant, Grant: &nonPathGrant}, delta,
				}}
			}
			_, err = s.Installation.InstallApprovalOption(t.Context(), "checkpoint-a", option)
			testutil.FailErr(t, "install all projections", err)
			if owner != nil {
				owner.Close()
			}
			if approvalRuntimeCount(s) != 1 {
				t.Fatal("missing runtime authority before revoke")
			}
			if len(gate.ListGrants("chat-a")) != 1 {
				t.Fatal("missing lease projection before revoke")
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(`{"ids":["grant_shared"]}`))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			s.Grants.HandleRevokeApprovalGrants(response, req)
			var result wire.RevokeApprovalGrantsResponse
			testutil.FailErr(t, "decode revoke", json.Unmarshal(response.Body.Bytes(), &result))
			if response.Code != http.StatusOK || len(result.Results) != 1 || !result.Results[0].Revoked {
				t.Fatalf("revoke status %d: %s", response.Code, response.Body.String())
			}
			if len(gate.ListGrants("chat-a")) != 0 {
				t.Fatal("one revocation left the lease active")
			}
			if approvalRuntimeCount(s) != 0 {
				t.Fatal("one revocation left runtime authority active")
			}
			if owner != nil {
				borrowed, err := socket.Binding.Acquire()
				if !errors.Is(err, socketref.ErrUnbound) {
					if borrowed != nil {
						borrowed.Close()
					}
					t.Fatalf("revocation retained socket object: %v", err)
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

func approvalRuntimeCount(s *Handler) int {
	listenOK, _ := s.Installation.Listen.SessionPorts("chat-a")
	loopbackOK, _ := s.Installation.Loopback.SessionPorts("chat-a")
	portCount := 0
	if listenOK {
		portCount++
	}
	if loopbackOK {
		portCount++
	}
	return len(s.Installation.ReadPaths.SessionWriteRoots("chat-a", "")) +
		len(s.Installation.WriteRoots.SessionWriteRoots("chat-a", "")) + portCount +
		len(s.Installation.Sockets.ListChatGrants("chat-a")) +
		len(s.Installation.DirectIP.ListChatGrants("chat-a"))
}
