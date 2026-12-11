package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const i12DefaultSeed uint64 = 0x55413130493132 // "UA10I12"

type i12DiscoveredApp struct {
	gate         *settings.DeferredGate
	capStore     hitl.CapabilityGrantStore
	admin        *capabilityadmin.Handler
	pathRuntimes map[string]*approvalstate.SandboxPathGrantRuntime
	portRuntimes map[string]*approvalstate.SandboxPortGrantRuntime
	grantedPaths map[string]*grantedpath.Runtime
}

func i12Seed(t *testing.T) uint64 {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("LYCAON_I12_SEED"))
	if raw == "" {
		return i12DefaultSeed
	}
	v, err := strconv.ParseUint(raw, 0, 64)
	testutil.FailErr(t, "parse LYCAON_I12_SEED", err)
	return v
}

func discoverBuiltConsumers(t *testing.T, built *ServeApp) i12DiscoveredApp {
	t.Helper()
	if built == nil || built.Sessions == nil || built.Server == nil {
		t.Fatal("built app missing Sessions or Server")
	}
	d := i12DiscoveredApp{
		admin:        &built.Server.Admin.Capabilities,
		pathRuntimes: map[string]*approvalstate.SandboxPathGrantRuntime{},
		portRuntimes: map[string]*approvalstate.SandboxPortGrantRuntime{},
		grantedPaths: map[string]*grantedpath.Runtime{},
	}
	rv := reflect.ValueOf(built.Sessions).Elem()
	rt := rv.Type()
	for i := range rt.NumField() {
		f := rt.Field(i)
		val := rv.Field(i)
		if !f.IsExported() {
			continue
		}
		switch typed := val.Interface().(type) {
		case *approvalstate.SandboxPathGrantRuntime:
			if typed == nil {
				t.Fatalf("built.Sessions.%s is nil", f.Name)
			}
			d.pathRuntimes[f.Name] = typed
		case *approvalstate.SandboxPortGrantRuntime:
			if typed == nil {
				t.Fatalf("built.Sessions.%s is nil", f.Name)
			}
			d.portRuntimes[f.Name] = typed
		}
	}
	deferred, ok := built.Sessions.ApprovalGate.(*settings.DeferredGate)
	if !ok || !deferred.Sealed() {
		t.Fatalf("built.Sessions.ApprovalGate = %T (sealed=%v), want sealed *settings.DeferredGate", built.Sessions.ApprovalGate, ok && deferred.Sealed())
	}
	if d.admin.Installation.Gate != built.Sessions.ApprovalGate {
		t.Fatal("built capabilityadmin Installation.Gate differs from built.Sessions.ApprovalGate")
	}
	capStore, ok := built.Sessions.ApprovalGate.(hitl.CapabilityGrantStore)
	if !ok {
		t.Fatalf("built ApprovalGate (%T) does not implement hitl.CapabilityGrantStore", built.Sessions.ApprovalGate)
	}
	d.gate = deferred
	d.capStore = capStore
	pathReader, ok := built.Sessions.ApprovalGate.(hitl.PathGrantReader)
	if !ok {
		t.Fatalf("built ApprovalGate (%T) does not implement hitl.PathGrantReader", built.Sessions.ApprovalGate)
	}
	granted := grantedpath.NewRuntime()
	granted.SetPathGrantsSource(pathReader.PathGrants)
	d.grantedPaths["ApprovalGate"] = granted
	if len(d.pathRuntimes) == 0 || len(d.portRuntimes) == 0 || len(d.grantedPaths) == 0 {
		t.Fatalf("incomplete consumer discovery: paths=%d ports=%d granted=%d", len(d.pathRuntimes), len(d.portRuntimes), len(d.grantedPaths))
	}
	return d
}

func discoverPredicateSubjectFields() []string {
	rt := reflect.TypeFor[hitl.ApprovalGrantPredicate]()
	var fields []string
	for i := range rt.NumField() {
		f := rt.Field(i)
		if f.IsExported() && f.Type.Kind() == reflect.Pointer {
			fields = append(fields, f.Name)
		}
	}
	return fields
}

func revokeViaCapabilityAdmin(t *testing.T, admin *capabilityadmin.Handler, grantID string) {
	t.Helper()
	body := fmt.Sprintf(`{"ids":[%q]}`, grantID)
	req := httptest.NewRequest(http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	admin.Grants.HandleRevokeApprovalGrants(resp, req)
	var decoded wire.RevokeApprovalGrantsResponse
	testutil.FailErr(t, "decode revoke response", json.Unmarshal(resp.Body.Bytes(), &decoded))
	if resp.Code != http.StatusOK || len(decoded.Results) != 1 || !decoded.Results[0].Revoked {
		t.Fatalf("capabilityadmin revoke(%s) = %d %s", grantID, resp.Code, resp.Body.String())
	}
}

func randTag(rng *rand.Rand, prefix string) string {
	return fmt.Sprintf("%s_%x", prefix, rng.Uint64())
}

// TestBootAuthorityWiringI12 verifies systemic invariant I12:
// On the app as app.Build wires it, for every authority kind the gate accepts:
// before the seal nothing is covered; an applied grant is covered by every
// enforcing consumer of that kind, for its session and project only; revoking
// it leaves none covered.
func TestBootAuthorityWiringI12(t *testing.T) {
	seed := i12Seed(t)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("I12 FAILURE — reproduce with LYCAON_I12_SEED=0x%x", seed)
		}
	})

	// 1. Before seal: unsealed *settings.DeferredGate yields nothing and refuses mutations.
	unsealedStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "unsealed-approvals.yaml"))
	testutil.FailErr(t, "open unsealed store", err)
	_, unsealed := settings.NewGateBuilder(unsealedStore)
	if len(unsealed.PathGrants("chat-u", "proj-u")) != 0 || len(unsealed.PortGrants("chat-u", "proj-u")) != 0 ||
		len(unsealed.ListGrants("chat-u")) != 0 || unsealed.HasOnceGrant("any") ||
		unsealed.ControlPlanePermit(confine.ControlPlaneInvocation{}, confine.ControlPlaneAccessBinding{}, "d") != nil ||
		unsealed.RestoreUnavailableSocketGrant(hitl.ApprovalGrant{ID: "g-u", ChatSessionID: "chat-u"}) {
		t.Fatal("unsealed DeferredGate reported non-empty coverage before seal")
	}
	if _, found := unsealed.FindGrantByID("g-u"); found {
		t.Fatal("unsealed DeferredGate.FindGrantByID found grant before seal")
	}
	if _, live := unsealed.AskQuietLive("chat-u", "key-u"); live {
		t.Fatal("unsealed DeferredGate.AskQuietLive reported live quiet before seal")
	}
	if _, created := unsealed.PutAskQuiet(hitl.AskQuiet{ID: "q-u", ChatSessionID: "chat-u", Key: "key-u"}, 60); created {
		t.Fatal("unsealed DeferredGate.PutAskQuiet created quiet before seal")
	}

	// 2. Boot the real app as production does via app.Build.
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("FIREWORKS_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	built, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = built.Close() })

	appConsumers := discoverBuiltConsumers(t, built)
	workRoot := t.TempDir()

	// 3. Keyed by the product's closed authority-delta catalog (hitl.AuthorityDeltaKinds).
	//    Any new AuthorityDeltaKind added without a handler fails the test.
	deltaHandlers := map[hitl.AuthorityDeltaKind]func(*testing.T){
		hitl.AuthorityCurrentAction: func(t *testing.T) {
			chat := randTag(rng, "chat-ca")
			rollback, err := appConsumers.admin.Installation.InstallApprovalOption(t.Context(), randTag(rng, "cp-ca"), hitl.ApprovalOption{
				ID:        "opt-once",
				Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityCurrentAction}},
			})
			testutil.FailErr(t, "install current_action", err)
			if rollback != nil {
				rollback()
			}
			if got := appConsumers.gate.ListGrants(chat); len(got) != 0 {
				t.Fatalf("current_action left grants %+v", got)
			}
		},
		hitl.AuthorityAskQuiet: func(t *testing.T) {
			chat, otherChat := randTag(rng, "chat-q"), randTag(rng, "chat-q-other")
			key, otherKey := randTag(rng, "key"), randTag(rng, "key-other")
			qID := randTag(rng, "quiet")
			if _, ok := unsealed.PutAskQuiet(hitl.AskQuiet{ID: qID, ChatSessionID: chat, Key: key}, 120); ok {
				t.Fatal("unsealed PutAskQuiet returned created=true")
			}
			stored, ok := appConsumers.gate.PutAskQuiet(hitl.AskQuiet{ID: qID, ChatSessionID: chat, Key: key, Label: "quiet"}, 120)
			if !ok {
				t.Fatal("sealed PutAskQuiet returned created=false")
			}
			if _, live := appConsumers.gate.AskQuietLive(chat, key); !live {
				t.Fatal("AskQuietLive false after PutAskQuiet")
			}
			if _, live := appConsumers.gate.AskQuietLive(otherChat, key); live {
				t.Fatal("AskQuietLive leaked to other chat")
			}
			if _, live := appConsumers.gate.AskQuietLive(chat, otherKey); live {
				t.Fatal("AskQuietLive leaked to other key")
			}
			if !appConsumers.gate.RevokeAskQuiet(stored.ID) {
				t.Fatalf("RevokeAskQuiet(%s) returned false", stored.ID)
			}
			if _, live := appConsumers.gate.AskQuietLive(chat, key); live {
				t.Fatal("AskQuietLive still live after RevokeAskQuiet")
			}
		},
		hitl.AuthorityTrustDestination: func(t *testing.T) {
			// TrustDestination routes through built capabilityadmin.Installation;
			// an unknown provider must be rejected cleanly without mutating gate state.
			_, err := appConsumers.admin.Installation.InstallApprovalOption(t.Context(), randTag(rng, "cp-trust"), hitl.ApprovalOption{
				ID: "opt-trust",
				Authority: []hitl.ApprovalAuthorityDelta{{
					Kind: hitl.AuthorityTrustDestination,
					TrustDestination: &hitl.TrustDestinationDelta{
						ProviderID:    randTag(rng, "missing-provider"),
						DestinationID: randTag(rng, "dest"),
						Label:         "example.invalid",
					},
				}},
			})
			if err == nil {
				t.Fatal("TrustDestination for unknown provider unexpectedly succeeded")
			}
		},
		hitl.AuthorityGrant: func(t *testing.T) {
			verifyAllGrantSubjectsI12(t, rng, unsealed, appConsumers, workRoot)
		},
	}

	for _, kind := range hitl.AuthorityDeltaKinds() {
		handler, ok := deltaHandlers[kind]
		if !ok {
			t.Fatalf("authority kind %q from hitl.AuthorityDeltaKinds() has no I12 wiring harness entry", kind)
		}
		t.Run("delta/"+string(kind), handler)
	}
}

func verifyAllGrantSubjectsI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp, workRoot string) {
	t.Helper()
	// Keyed by pointer fields discovered on hitl.ApprovalGrantPredicate.
	// Any new typed subject added to ApprovalGrantPredicate without a handler fails.
	subjectHandlers := map[string]func(*testing.T){
		"Path": func(t *testing.T) {
			for i := range 4 {
				access := pathgrant.AccessWrite
				if i%2 == 1 {
					access = pathgrant.AccessRead
				}
				tree := (i/2)%2 == 0
				scope := hitl.ApprovalGrantScopeChat
				if rng.IntN(2) == 1 {
					scope = hitl.ApprovalGrantScopeProject
				}
				verifyPathGrantI12(t, rng, unsealed, app, workRoot, access, tree, scope)
			}
		},
		"LocalPort": func(t *testing.T) {
			for i := range 4 {
				anyPort := i == 3
				listen := i%2 == 0 || i == 2
				connect := i%2 == 1 || i == 2
				scope := hitl.ApprovalGrantScopeChat
				if rng.IntN(2) == 1 {
					scope = hitl.ApprovalGrantScopeProject
				}
				port := 0
				if !anyPort {
					port = 1024 + rng.IntN(60000)
				}
				verifyPortGrantI12(t, rng, unsealed, app, hitl.LocalPort{Port: port, AnyPort: anyPort, Listen: listen, Connect: connect}, scope)
			}
		},
		"Socket": func(t *testing.T) {
			verifySocketGrantI12(t, rng, unsealed, app)
		},
		"DirectIP": func(t *testing.T) {
			verifyDirectIPGrantI12(t, rng, unsealed, app)
		},
		"ControlPlane": func(t *testing.T) {
			verifyControlPlaneGrantI12(t, rng, unsealed, app, workRoot)
		},
		"Host": func(t *testing.T) {
			verifyHostGrantI12(t, rng, unsealed, app)
		},
	}

	for _, field := range discoverPredicateSubjectFields() {
		handler, ok := subjectHandlers[field]
		if !ok {
			t.Fatalf("ApprovalGrantPredicate.%s has no I12 wiring harness entry", field)
		}
		t.Run("subject/"+field, handler)
	}
}

func verifyPathGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp, workRoot string, access pathgrant.Access, tree bool, scope hitl.ApprovalGrantScope) {
	t.Helper()
	sessionID, otherSession := randTag(rng, "chat-p"), randTag(rng, "chat-p-other")
	projectID, otherProject := randTag(rng, "proj-p"), randTag(rng, "proj-p-other")
	dir := filepath.Join(workRoot, randTag(rng, "dir"))
	testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	child := filepath.Join(dir, "child.txt")
	testutil.FailErr(t, "write child", os.WriteFile(child, []byte("ok"), 0o600))
	sibling := filepath.Join(workRoot, randTag(rng, "sib")+".txt")
	testutil.FailErr(t, "write sibling", os.WriteFile(sibling, []byte("no"), 0o600))

	target := dir
	if !tree {
		target = child
	}
	canonTarget, canonChild, canonSibling := pathgrant.Canonical(target), pathgrant.Canonical(child), pathgrant.Canonical(sibling)
	grantID := randTag(rng, "grant_path")
	grant := hitl.ApprovalGrant{
		ID: grantID, Title: "i12-path", Scope: scope,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath, Pattern: canonTarget,
			Path: &pathgrant.Path{Path: canonTarget, Access: access, Tree: tree},
		},
	}
	if scope == hitl.ApprovalGrantScopeChat {
		grant.ChatSessionID = sessionID
	} else {
		grant.ProjectID = projectID
		grant.GrantedByPersonID = "person-1"
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(path) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(path)", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false", grantID)
	}
	if _, found := app.capStore.FindGrantByID(grantID); !found {
		t.Fatalf("FindGrantByID(%s) = false", grantID)
	}
	// Write runtimes carry tree writes; read runtimes carry reads, a tree
	// marked by its trailing separator.
	runtimeEntry := canonTarget
	if access == pathgrant.AccessRead && tree {
		runtimeEntry += string(filepath.Separator)
	}
	for name, rt := range app.pathRuntimes {
		want := (name == "SandboxWriteRoot" && access == pathgrant.AccessWrite && tree) ||
			(name == "SandboxReadPath" && access == pathgrant.AccessRead)
		if name != "SandboxWriteRoot" && name != "SandboxReadPath" {
			t.Fatalf("unhandled discovered path runtime %q", name)
		}
		if got := slices.Contains(rt.SessionWriteRoots(sessionID, projectID), runtimeEntry); got != want {
			t.Fatalf("%s(%s,%s) contains %q = %v, want %v", name, sessionID, projectID, runtimeEntry, got, want)
		}
		if slices.Contains(rt.SessionWriteRoots(otherSession, otherProject), runtimeEntry) {
			t.Fatalf("%s leaked %q to (%s,%s)", name, runtimeEntry, otherSession, otherProject)
		}
	}
	for name, rt := range app.grantedPaths {
		if _, ok := rt.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); !ok {
			t.Fatalf("%s.Covers(read, %q) = false, want true", name, canonChild)
		}
		if _, ok := rt.Covers(sessionID, projectID, canonChild, grantedpath.ModeWrite); ok != (access == pathgrant.AccessWrite) {
			t.Fatalf("%s.Covers(write, %q) = %v, want %v", name, canonChild, ok, access == pathgrant.AccessWrite)
		}
		if _, ok := rt.Covers(sessionID, projectID, canonSibling, grantedpath.ModeRead); ok {
			t.Fatalf("%s.Covers(sibling) = true, want false", name)
		}
		if _, ok := rt.Covers(otherSession, otherProject, canonChild, grantedpath.ModeRead); ok {
			t.Fatalf("%s leaked %q to (%s,%s)", name, canonChild, otherSession, otherProject)
		}
	}
	revokeViaCapabilityAdmin(t, app.admin, grantID)
	if _, found := app.capStore.FindGrantByID(grantID); found {
		t.Fatalf("FindGrantByID(%s) still true after revoke", grantID)
	}
	for name, rt := range app.pathRuntimes {
		if slices.Contains(rt.SessionWriteRoots(sessionID, projectID), runtimeEntry) {
			t.Fatalf("%s still contains %q after revoke", name, runtimeEntry)
		}
	}
	for name, rt := range app.grantedPaths {
		if _, ok := rt.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); ok {
			t.Fatalf("%s still covers %q after revoke", name, canonChild)
		}
	}
}

func verifyPortGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp, lp hitl.LocalPort, scope hitl.ApprovalGrantScope) {
	t.Helper()
	sessionID, otherSession := randTag(rng, "chat-lp"), randTag(rng, "chat-lp-other")
	projectID, otherProject := randTag(rng, "proj-lp"), randTag(rng, "proj-lp-other")
	grantID := randTag(rng, "grant_port")
	lpCopy := lp
	grant := hitl.ApprovalGrant{
		ID: grantID, Title: "i12-port", Scope: scope,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: lpCopy.Pattern(), LocalPort: &lpCopy,
		},
	}
	if scope == hitl.ApprovalGrantScopeChat {
		grant.ChatSessionID = sessionID
	} else {
		grant.ProjectID = projectID
		grant.GrantedByPersonID = "person-1"
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(port) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(port)", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false", grantID)
	}
	var wantPorts []uint16
	if !lp.AnyPort {
		wantPorts = []uint16{uint16(lp.Port)}
	}
	for name, rt := range app.portRuntimes {
		var want bool
		switch name {
		case "SandboxListen":
			want = lp.Listen
		case "SandboxLoopback":
			want = lp.Connect
		default:
			t.Fatalf("unhandled discovered port runtime %q", name)
		}
		ok, ports := rt.SessionPortsForProject(sessionID, projectID)
		if ok != want || (want && !slices.Equal(ports, wantPorts)) {
			t.Fatalf("%s(%s,%s) = (%v,%v), want (%v,%v)", name, sessionID, projectID, ok, ports, want, wantPorts)
		}
		if oOk, oPorts := rt.SessionPortsForProject(otherSession, otherProject); oOk {
			t.Fatalf("%s leaked ports %v to (%s,%s)", name, oPorts, otherSession, otherProject)
		}
	}
	revokeViaCapabilityAdmin(t, app.admin, grantID)
	for name, rt := range app.portRuntimes {
		if ok, ports := rt.SessionPortsForProject(sessionID, projectID); ok {
			t.Fatalf("%s still authorized %v after revoke", name, ports)
		}
	}
}

func verifySocketGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp) {
	t.Helper()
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
	target := hitl.ApprovalSocketTarget{ApprovedPath: sockGrant.ApprovedPath, ResolvedPath: sockGrant.ResolvedPath, Binding: sockGrant.Binding}

	chat, otherChat, restoreChat := randTag(rng, "chat-s"), randTag(rng, "chat-s-other"), randTag(rng, "chat-s-rest")
	grantID, restoreID := randTag(rng, "grant_sock"), randTag(rng, "grant_sock_rest")
	grant := hitl.ApprovalGrant{
		ID: grantID, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chat,
		ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategorySocketPath, Pattern: target.ApprovedPath,
			Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}},
		},
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(socket) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(socket)", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false", grantID)
	}
	owner.Close()

	crossChat := grant
	crossChat.ChatSessionID = otherChat
	err = app.admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID: grantID, ChatSessionID: otherChat, CheckpointID: randTag(rng, "cp-cross"),
		Delta: hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGrant, Grant: &crossChat},
	})
	if !errors.Is(err, capabilityadmin.ErrSocketIntentAnotherChat) {
		t.Fatalf("cross-chat RestoreUnavailableSocketIntent err = %v, want %v", err, capabilityadmin.ErrSocketIntentAnotherChat)
	}
	if got := app.capStore.ListGrants(otherChat); len(got) != 0 {
		t.Fatalf("otherChat received unexpected socket grants: %+v", got)
	}
	revokeViaCapabilityAdmin(t, app.admin, grantID)
	if _, found := app.capStore.FindGrantByID(grantID); found {
		t.Fatalf("socket grant %s survived revoke", grantID)
	}

	restored := grant
	restored.ID = restoreID
	restored.ChatSessionID = restoreChat
	testutil.FailErr(t, "RestoreUnavailableSocketIntent", app.admin.Installation.RestoreUnavailableSocketIntent(t.Context(), hitl.ChatGrant{
		ID: restoreID, ChatSessionID: restoreChat, CheckpointID: randTag(rng, "cp-rest"),
		Delta: hitl.ApprovalAuthorityDelta{Kind: hitl.AuthorityGrant, Grant: &restored},
	}))
	if held, found := app.capStore.FindGrantByID(restoreID); !found || held.ChatSessionID != restoreChat {
		t.Fatalf("restored socket intent = (%v, %q), want (true, %q)", found, held.ChatSessionID, restoreChat)
	}
	revokeViaCapabilityAdmin(t, app.admin, restoreID)
	if _, found := app.capStore.FindGrantByID(restoreID); found {
		t.Fatalf("restored socket grant %s survived revoke", restoreID)
	}
}

func verifyDirectIPGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp) {
	t.Helper()
	chat, otherChat := randTag(rng, "chat-dip"), randTag(rng, "chat-dip-other")
	grantID := randTag(rng, "grant_dip")
	lease := hitl.DirectIPLease{
		ActionDigest: randTag(rng, "act"), RequestDigest: randTag(rng, "req"),
		ConfinementDigest: randTag(rng, "conf"), ChatConfinementDigest: randTag(rng, "roots:dip"),
	}
	grant := hitl.ApprovalGrant{
		ID: grantID, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: lease.ChatConfinementDigest,
			DirectIP: &hitl.DirectIPSubject{Lease: lease},
		},
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(direct_ip) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(direct_ip)", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false", grantID)
	}
	if _, found := app.capStore.FindGrantByID(grantID); !found {
		t.Fatalf("FindGrantByID(%s) = false", grantID)
	}
	if len(app.capStore.ListGrants(otherChat)) != 0 {
		t.Fatalf("direct_ip grant leaked to %s", otherChat)
	}
	revokeViaCapabilityAdmin(t, app.admin, grantID)
	if _, found := app.capStore.FindGrantByID(grantID); found {
		t.Fatalf("direct_ip grant %s survived revoke", grantID)
	}
}

func verifyControlPlaneGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp, workRoot string) {
	t.Helper()
	chat, otherChat := randTag(rng, "chat-cp"), randTag(rng, "chat-cp-other")
	projectID := randTag(rng, "proj-cp")
	callID, digest := randTag(rng, "call"), randTag(rng, "digest")
	filePath := filepath.Join(workRoot, randTag(rng, "cp-file"))
	binding := confine.ControlPlaneAccessBinding{
		Path: filePath, ResolvedPath: filePath, Subject: confine.ControlPlaneStateTree,
		Access: confine.AccessRead, ParentIdentity: "parent-1", EntryIdentity: "entry-1",
	}
	cpID := confine.ControlPlaneInvocation{ProjectID: projectID, SessionID: chat, ToolCallID: callID}
	otherID := confine.ControlPlaneInvocation{ProjectID: projectID, SessionID: otherChat, ToolCallID: callID}
	grant := hitl.ApprovalGrant{
		ID: randTag(rng, "grant_cp"), Scope: hitl.ApprovalGrantScopeOnce, ChatSessionID: chat,
		Permit: &hitl.PermitBinding{
			Identity:     hitl.EffectPermitIdentity{SessionID: chat, ToolCallID: callID},
			ActionDigest: digest,
		},
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryControlPlane, Pattern: filePath,
			ControlPlane: &hitl.ApprovalControlPlaneAccess{ProjectID: projectID, Binding: binding},
		},
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(control_plane) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(control_plane)", err)
	if !created {
		t.Fatal("ApplyGrant(control_plane) created=false")
	}
	if app.capStore.ControlPlanePermit(cpID, binding, digest) == nil {
		t.Fatal("ControlPlanePermit = nil after ApplyGrant")
	}
	if app.capStore.ControlPlanePermit(otherID, binding, digest) != nil {
		t.Fatal("ControlPlanePermit leaked to other session")
	}
	app.capStore.ReleaseOnceCategory(chat, hitl.ApprovalGrantCategoryControlPlane)
	if app.capStore.ControlPlanePermit(cpID, binding, digest) != nil {
		t.Fatal("ControlPlanePermit still present after ReleaseOnceCategory")
	}
}

func verifyHostGrantI12(t *testing.T, rng *rand.Rand, unsealed *settings.DeferredGate, app i12DiscoveredApp) {
	t.Helper()
	chat, otherChat := randTag(rng, "chat-h"), randTag(rng, "chat-h-other")
	projectID := randTag(rng, "proj-h")
	host := fmt.Sprintf("svc-%x.example.com", rng.Uint32())
	scope := hitl.ApprovalGrantScopeChat
	if rng.IntN(2) == 1 {
		scope = hitl.ApprovalGrantScopeProject
	}
	grantID := randTag(rng, "grant_host")
	subj := hitl.HostSubjectFromPattern(host)
	grant := hitl.ApprovalGrant{
		ID: grantID, Title: "i12-host", Scope: scope,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryHost, Pattern: host, Host: &subj,
		},
	}
	if scope == hitl.ApprovalGrantScopeChat {
		grant.ChatSessionID = chat
	} else {
		grant.ProjectID = projectID
		grant.GrantedByPersonID = "person-1"
	}
	if created, err := unsealed.ApplyGrant(grant); err != nil || created {
		t.Fatalf("unsealed ApplyGrant(host) = (%v, %v), want (false, nil)", created, err)
	}
	created, err := app.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant(host)", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false", grantID)
	}
	if _, found := app.capStore.FindGrantByID(grantID); !found {
		t.Fatalf("FindGrantByID(%s) = false", grantID)
	}
	if scope == hitl.ApprovalGrantScopeChat && len(app.capStore.ListGrants(otherChat)) != 0 {
		t.Fatalf("host grant leaked to %s", otherChat)
	}
	revokeViaCapabilityAdmin(t, app.admin, grantID)
	if _, found := app.capStore.FindGrantByID(grantID); found {
		t.Fatalf("host grant %s survived revoke", grantID)
	}
}
