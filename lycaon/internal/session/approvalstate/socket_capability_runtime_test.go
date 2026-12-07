package approvalstate_test

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func tempSocket(t *testing.T) (approved, resolved string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sk") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = ln.Close() })
	resolved, err = filepath.EvalSymlinks(path)
	testutil.FailErr(t, "eval symlinks", err)
	return path, resolved
}

func applySocketChatGrant(store hitl.CapabilityGrantStore, rootSessionID string, g confine.SocketGrant, grantID, checkpointID string, expiresAt *time.Time) bool {
	target := hitl.ApprovalSocketTarget{ApprovedPath: g.ApprovedPath, ResolvedPath: g.ResolvedPath, Binding: g.Binding}
	grant := hitl.ApprovalGrant{
		ID:               grantID,
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    rootSessionID,
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: g.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
		ApprovedPath:     g.ApprovedPath,
		ResolvedPath:     g.ResolvedPath,
		Binding:          g.Binding,
		ExpiresAt:        expiresAt,
		OwnerOperationID: checkpointID,
	}
	created, err := store.ApplyGrant(grant)
	return err == nil && created
}

func TestSocketCapabilityRuntimeTimeBoundExpires(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	approved, resolved := tempSocket(t)
	grant := socketRuntimeGrant(t, approved, resolved)

	// A live time bound authorizes at the boundary.
	future := time.Now().UTC().Add(time.Hour)
	applySocketChatGrant(store, root, grant, "grant_ttl", "cp-ttl", &future)
	if got := rt.AppliedGrants(root); len(got) != 1 {
		t.Fatalf("live time-bound grant absent from boundary: %+v", got)
	}

	_, _ = store.RevokeGrant("grant_ttl")
	past := time.Now().UTC().Add(-time.Minute)
	applySocketChatGrant(store, root, grant, "grant_ttl", "cp-ttl", &past)
	if got := rt.AppliedGrants(root); len(got) != 0 {
		t.Fatalf("expired time-bound grant still authorizes: %+v", got)
	}
	// Expired rows remain available for review.
	if rows := store.ListGrants(root); len(rows) != 1 || rows[0].ExpiresAt == nil {
		t.Fatalf("ListGrants = %+v", rows)
	}
}

func TestSocketTaskGrantKeepsSeparateInstallers(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	approved, resolved := tempSocket(t)
	grant := socketRuntimeGrant(t, approved, resolved)
	if !applySocketChatGrant(store, "root", grant, "grant_a", "cp-1", nil) {
		t.Fatal("initial grant was not stored")
	}
	if !applySocketChatGrant(store, "root", grant, "grant_b", "cp-2", nil) {
		t.Fatal("second approval was not recorded")
	}
	if ok, err := store.RevokeGrantInstalledBy("grant_b", "cp-2"); err != nil || !ok {
		t.Fatalf("second installer could not revoke its grant: ok=%v err=%v", ok, err)
	}
	rows := store.ListGrants("root")
	if len(rows) != 1 || rows[0].ID != "grant_a" || rows[0].OwnerOperationID != "cp-1" {
		t.Fatalf("first approval changed after rollback: %+v", rows)
	}
}

func TestSocketCapabilityRuntimeTaskGrantRevalidate(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	approved, resolved := tempSocket(t)

	applySocketChatGrant(store, root, socketRuntimeGrant(t, approved, resolved), "grant_t", "cp-1", nil)
	got := rt.AppliedGrants(root)
	if len(got) != 1 || got[0].ResolvedPath != resolved {
		t.Fatalf("AppliedGrants = %+v", got)
	}

	if err := os.Remove(approved); err != nil {
		testutil.FailErr(t, "remove socket", err)
	}
	if live := rt.AppliedGrants(root); len(live) != 0 {
		t.Fatalf("stale grant should drop, got %+v", live)
	}
}

func TestSocketCapabilityRuntimeApplicationCapAndDedupe(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	base, err := os.MkdirTemp("", "skcap") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	grants := make([]confine.SocketGrant, 0, confine.MaxSocketGrants+2)
	listeners := make([]net.Listener, 0, confine.MaxSocketGrants+2)
	t.Cleanup(func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	})
	for i := 0; i < confine.MaxSocketGrants+2; i++ {
		path := filepath.Join(base, fmt.Sprintf("s%02d.sock", i))
		_ = os.Remove(path)
		ln, err := net.Listen("unix", path)
		testutil.FailErr(t, "listen", err)
		listeners = append(listeners, ln)
		resolved, err := filepath.EvalSymlinks(path)
		testutil.FailErr(t, "eval", err)
		g := socketRuntimeGrant(t, path, resolved)
		grants = append(grants, g)
		applySocketChatGrant(store, root, g, fmt.Sprintf("grant_t_%02d", i), "cp", nil)
	}
	if len(rt.AppliedGrants(root)) != confine.MaxSocketGrants {
		t.Fatalf("applied = %d want the per-execution cap %d", len(rt.AppliedGrants(root)), confine.MaxSocketGrants)
	}
	if got := len(store.ListGrants(root)); got != confine.MaxSocketGrants+2 {
		t.Fatalf("approved grants held = %d, want every approval", got)
	}
	applySocketChatGrant(store, root, grants[0], "grant_t_00", "cp2", nil)
	if got := len(store.ListGrants(root)); got != confine.MaxSocketGrants+2 {
		t.Fatalf("re-grant of a live pair must not duplicate it, got %d", got)
	}
}

func TestSocketCapabilityRuntimeRevokeByID(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	approved, resolved := tempSocket(t)
	applySocketChatGrant(store, root, socketRuntimeGrant(t, approved, resolved), "grant_t", "cp", nil)
	if ok, err := store.RevokeGrant("grant_t"); err != nil || !ok {
		t.Fatalf("revoke found no grant: ok=%v err=%v", ok, err)
	}
	if len(rt.AppliedGrants(root)) != 0 {
		t.Fatalf("revoke must drop the grant, got %+v", rt.AppliedGrants(root))
	}
	if ok, err := store.RevokeGrant("grant_t"); err != nil || ok {
		t.Fatalf("second revoke found a grant: ok=%v err=%v", ok, err)
	}
}

func TestSocketCapabilityRuntimePermitOnce(t *testing.T) {
	rt := approvalstate.NewSocketCapabilityRuntime()
	t.Cleanup(rt.Close)
	approved, resolved := tempSocket(t)
	g := socketRuntimeGrant(t, approved, resolved)
	rt.IssuePermit("sess-1", hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "tc-1"}, "digest-1", g)
	ok, err := rt.ConsumePermit(hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "tc-1"}, "digest-1", g)
	testutil.FailErr(t, "ConsumePermit", err)
	if !ok {
		t.Fatal("first consume must succeed")
	}
	if got := rt.AuthorizedGrants("sess-1", hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "tc-1"}, "digest-1", []confine.SocketGrant{g}); len(got) != 0 {
		t.Fatalf("consumed permit still authorizes: %+v", got)
	}
	ok, err = rt.ConsumePermit(hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "tc-1"}, "digest-1", g)
	if ok || err != nil {
		t.Fatalf("second consume must fail: ok=%v err=%v", ok, err)
	}
}

// Unconsumed permits are bounded: past the store capacity the oldest is
// evicted while the newest still consumes once.
func TestSocketCapabilityRuntimePermitsAreBounded(t *testing.T) {
	rt := approvalstate.NewSocketCapabilityRuntime()
	t.Cleanup(rt.Close)
	g := confine.SocketGrant{ApprovedPath: "/fixture/service.sock", ResolvedPath: "/fixture/service.sock", Binding: socketref.Binding{Enforcement: socketref.KernelPathname}}
	identity := func(i int) hitl.EffectPermitIdentity {
		return hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: fmt.Sprintf("tc-%d", i)}
	}
	for i := 0; i <= scopedstore.DefaultEntries; i++ {
		rt.IssuePermit("sess-1", identity(i), "digest", g)
	}
	if ok, err := rt.ConsumePermit(identity(0), "digest", g); ok || err != nil {
		t.Fatalf("oldest permit survived past capacity: ok=%v err=%v", ok, err)
	}
	newest := identity(scopedstore.DefaultEntries)
	if ok, err := rt.ConsumePermit(newest, "digest", g); !ok || err != nil {
		t.Fatalf("newest permit lost: ok=%v err=%v", ok, err)
	}
	if ok, _ := rt.ConsumePermit(newest, "digest", g); ok {
		t.Fatal("consumed permit authorized a second time")
	}
}

func TestSocketCapabilityRuntimeAuthorizedGrants(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	aApproved, aResolved := tempSocket(t)
	bApproved, bResolved := tempSocket(t)
	ga := socketRuntimeGrant(t, aApproved, aResolved)
	gb := socketRuntimeGrant(t, bApproved, bResolved)
	applySocketChatGrant(store, root, ga, "grant_t", "cp", nil)
	rt.IssuePermit(root, hitl.EffectPermitIdentity{SessionID: "worker-1", ToolCallID: "tc-2"}, "digest-2", gb)

	got := rt.AuthorizedGrants(root, hitl.EffectPermitIdentity{SessionID: "worker-1", ToolCallID: "tc-2"}, "digest-2", []confine.SocketGrant{ga, gb})
	if len(got) != 2 {
		t.Fatalf("AuthorizedGrants = %+v", got)
	}
}

func TestSocketCapabilityRuntimeListAllChatGrants(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	approvedA, resolvedA := tempSocket(t)
	approvedB, resolvedB := tempSocket(t)
	applySocketChatGrant(store, "root-a", socketRuntimeGrant(t, approvedA, resolvedA), "grant_a", "cp", nil)
	applySocketChatGrant(store, "root-b", socketRuntimeGrant(t, approvedB, resolvedB), "grant_b", "cp", nil)

	all := store.ListGrants("")
	if len(all) != 2 {
		t.Fatalf("ListGrants roots = %+v want 2", all)
	}

	rt.ForgetSession("root-a")
	all = store.ListGrants("")
	if len(all) != 1 || all[0].ChatSessionID != "root-b" || all[0].ID != "grant_b" {
		t.Fatalf("after forget, ListGrants = %+v want only root-b", all)
	}
}

func TestSocketCapabilityRuntimeForgetSession(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	root := "coord-root"
	approved, resolved := tempSocket(t)
	g := socketRuntimeGrant(t, approved, resolved)
	applySocketChatGrant(store, root, g, "grant_t", "cp", nil)
	rt.IssuePermit(root, hitl.EffectPermitIdentity{SessionID: root, ToolCallID: "tc-1"}, "digest-1", g)
	rt.ForgetSession(root)
	if len(rt.AppliedGrants(root)) != 0 {
		t.Fatal("ForgetSession must clear task grants")
	}
	ok, _ := rt.ConsumePermit(hitl.EffectPermitIdentity{SessionID: root, ToolCallID: "tc-1"}, "digest-1", g)
	if ok {
		t.Fatal("ForgetSession must clear permits")
	}
}

func socketRuntimeGrant(t *testing.T, approved, resolved string) confine.SocketGrant {
	t.Helper()
	g := confine.SocketGrant{ApprovedPath: approved, ResolvedPath: resolved}
	if socketref.Platform().Command == socketref.RetainedObject {
		owner, err := socketref.Capture(approved)
		testutil.FailErr(t, "capture socket", err)
		t.Cleanup(func() { owner.Close() })
		g.Binding = owner.Binding()
	}
	return g
}
