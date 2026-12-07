//go:build linux || darwin

package approvalstate

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func ownedSocketFixture(t *testing.T) (string, func() (confine.SocketGrant, *socketref.Lease)) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "so-") //nolint:usetesting // Unix paths are bounded by the kernel.
	testutil.FailErr(t, "socket fixture directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
	path := filepath.Join(root, "socket")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "socket fixture listener", err)
	t.Cleanup(func() { _ = listener.Close() })
	return path, func() (confine.SocketGrant, *socketref.Lease) {
		owner, err := socketref.Capture(path)
		testutil.FailErr(t, "capture socket fixture", err)
		t.Cleanup(owner.Close)
		resolved, err := filepath.EvalSymlinks(path)
		testutil.FailErr(t, "resolve socket fixture", err)
		return confine.SocketGrant{ApprovedPath: path, ResolvedPath: resolved, Binding: owner.Binding()}, owner
	}
}

func assertSocketBinding(t *testing.T, binding socketref.Binding, live bool) {
	t.Helper()
	lease, err := binding.Acquire()
	if live {
		testutil.FailErr(t, "acquire live socket binding", err)
		lease.Close()
	} else if !errors.Is(err, socketref.ErrUnbound) {
		if lease != nil {
			lease.Close()
		}
		t.Fatalf("retired binding acquire = %v", err)
	}
}

func TestSocketPermitOwnersReleaseAtRealRuntimeBoundaries(t *testing.T) {
	for _, terminal := range []string{"revoke", "consume", "release-root", "forget-root", "forget-child", "close"} {
		t.Run(terminal, func(t *testing.T) {
			_, capture := ownedSocketFixture(t)
			grant, initial := capture()
			runtime := NewSocketCapabilityRuntime()
			defer runtime.Close()
			ident := hitl.EffectPermitIdentity{SessionID: "child", ToolCallID: "call"}
			runtime.IssuePermit("root", ident, "digest", grant)
			initial.Close()
			assertSocketBinding(t, grant.Binding, true)
			if len(runtime.AuthorizedGrants("", ident, "digest", []confine.SocketGrant{grant})) != 1 {
				t.Fatal("issued permit not visible")
			}
			switch terminal {
			case "revoke":
				runtime.RevokePermit(ident, "digest", grant)
			case "consume":
				ok, err := runtime.ConsumePermit(ident, "digest", grant)
				testutil.FailErr(t, "consume permit", err)
				if !ok {
					t.Fatal("permit was not consumed")
				}
			case "release-root":
				runtime.ReleaseRun("root")
			case "forget-root":
				runtime.ForgetSession("root")
			case "forget-child":
				runtime.ForgetSession("child")
			case "close":
				runtime.Close()
			}
			assertSocketBinding(t, grant.Binding, false)
			if len(runtime.AuthorizedGrants("", ident, "digest", []confine.SocketGrant{grant})) != 0 {
				t.Fatal("terminal permit retained slot")
			}
		})
	}
}

func TestSocketPermitReplacementAndEvictionCloseOwners(t *testing.T) {
	_, capture := ownedSocketFixture(t)
	runtime := NewSocketCapabilityRuntime()
	defer runtime.Close()
	grant, initial := capture()
	ident := hitl.EffectPermitIdentity{SessionID: "child", ToolCallID: "one"}
	runtime.IssuePermit("root", ident, "digest", grant)
	initial.Close()
	assertSocketBinding(t, grant.Binding, true)
	runtime.IssuePermit("root", ident, "digest", grant)
	assertSocketBinding(t, grant.Binding, true)
	runtime.RevokePermit(ident, "digest", grant)
	assertSocketBinding(t, grant.Binding, false)
}

func TestSocketChatExpiryAndReplacementPreserveIntent(t *testing.T) {
	path, capture := ownedSocketFixture(t)
	store := settings.NewMemoryCapabilityGrantStore()
	runtime := NewSocketCapabilityRuntime(store)
	defer runtime.Close()
	applySocket := func(id, checkpoint string, g confine.SocketGrant, expiresAt *time.Time) bool {
		target := hitl.ApprovalSocketTarget{ApprovedPath: g.ApprovedPath, ResolvedPath: g.ResolvedPath, Binding: g.Binding}
		created, err := store.ApplyGrant(hitl.ApprovalGrant{
			ID:               id,
			Scope:            hitl.ApprovalGrantScopeChat,
			ChatSessionID:    "root",
			Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: g.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
			ApprovedPath:     g.ApprovedPath,
			ResolvedPath:     g.ResolvedPath,
			Binding:          g.Binding,
			ExpiresAt:        expiresAt,
			OwnerOperationID: checkpoint,
		})
		return err == nil && created
	}
	old, oldOwner := capture()
	expiry := time.Now().Add(80 * time.Millisecond)
	deadline := expiry
	if !applySocket("old", "checkpoint", old, &expiry) {
		t.Fatal("install chat grant")
	}
	oldOwner.Close()
	expiry = time.Now().Add(2 * time.Hour)
	exported := store.ListGrants("root")
	if len(exported) != 1 || exported[0].ExpiresAt == nil || !exported[0].ExpiresAt.Equal(deadline) {
		t.Fatal("caller changed authoritative expiry")
	}
	*exported[0].ExpiresAt = expiry
	if !store.ListGrants("root")[0].ExpiresAt.Equal(deadline) {
		t.Fatal("reader changed authoritative expiry")
	}
	waitUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntil) {
		lease, err := old.Binding.Acquire()
		if errors.Is(err, socketref.ErrUnbound) {
			break
		}
		if lease != nil {
			lease.Close()
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertSocketBinding(t, old.Binding, false)
	if len(store.ListGrants("root")) != 1 {
		t.Fatal("expiry discarded intent")
	}
	if err := os.Rename(path, path+"-old"); err != nil {
		testutil.FailErr(t, "move original socket", err)
	}
	replacement, err := net.Listen("unix", path)
	testutil.FailErr(t, "replacement listener", err)
	defer replacement.Close()
	fresh, freshOwner := capture()
	if !applySocket("fresh", "new-checkpoint", fresh, nil) {
		t.Fatal("fresh approval not installed")
	}
	freshOwner.Close()
	rows := store.ListGrants("root")
	var foundOldUnavailable, foundFreshLive bool
	for _, row := range rows {
		if row.ID == "old" && row.Unavailable {
			foundOldUnavailable = true
		}
		if row.ID == "fresh" && !row.Unavailable {
			foundFreshLive = true
		}
	}
	if len(rows) != 2 || !foundOldUnavailable || !foundFreshLive {
		t.Fatalf("replacement lost stale intent: %+v", rows)
	}
	if got := runtime.AppliedGrants("root"); len(got) != 1 || got[0].Binding != fresh.Binding {
		t.Fatalf("applied grants = %+v", got)
	}
}

func TestSocketPermitCapacityBoundsDistinctLiveReferencesWithoutGC(t *testing.T) {
	_, capture := ownedSocketFixture(t)
	runtime := NewSocketCapabilityRuntime()
	defer runtime.Close()
	var prior []socketref.Binding
	limit := scopedstore.DefaultEntries
	for i := range limit + 4 {
		grant, owner := capture()
		runtime.IssuePermit("root", hitl.EffectPermitIdentity{SessionID: "child", ToolCallID: fmt.Sprint(i)}, "digest", grant)
		owner.Close()
		prior = append(prior, grant.Binding)
		assertSocketBinding(t, grant.Binding, true)
		if i >= limit {
			assertSocketBinding(t, prior[i-limit], false)
		}
	}
	runtime.Close()
	for _, binding := range prior {
		assertSocketBinding(t, binding, false)
	}
}
