//go:build darwin

package approvalstate

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestKernelPathnameIntentCannotBecomeProcessBoundAuthority(t *testing.T) {
	path, capture := ownedSocketFixture(t)
	resolved, err := filepath.EvalSymlinks(path)
	testutil.FailErr(t, "resolve saved socket intent", err)
	for _, binding := range []socketref.Binding{{}, {Enforcement: socketref.KernelPathname}} {
		store := settings.NewMemoryCapabilityGrantStore()
		runtime := NewSocketCapabilityRuntime(store)
		target := hitl.ApprovalSocketTarget{ApprovedPath: path, ResolvedPath: resolved, Binding: binding}
		saved := hitl.ApprovalGrant{
			ID:            "saved-path",
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: "root",
			Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: path, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
			ApprovedPath:  path,
			ResolvedPath:  resolved,
			Binding:       binding,
			Unavailable:   true,
		}
		if !store.RestoreUnavailableSocketGrant(saved) {
			t.Fatal("saved pathname intent was discarded")
		}
		if len(runtime.AppliedGrants("root")) != 0 {
			t.Fatal("saved pathname intent acquired retained authority")
		}
		rows := store.ListGrants("root")
		if len(rows) != 1 || !rows[0].Unavailable || rows[0].Binding.Mode() != socketref.KernelPathname {
			t.Fatalf("saved interpretation changed: %+v", rows)
		}
		testutil.FailErr(t, "rename original service", os.Rename(path, path+"-old"))
		replacement, err := net.Listen("unix", path)
		testutil.FailErr(t, "restart service at saved name", err)
		if len(runtime.AppliedGrants("root")) != 0 {
			t.Fatal("service restart revived pathname authority")
		}
		grant, owner := capture()
		if grant.Binding.Mode() != socketref.RetainedObject || grant.Binding.ID == "" {
			t.Fatal("fresh approval has no retained recipient")
		}
		freshTarget := hitl.ApprovalSocketTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}
		if created, err := store.ApplyGrant(hitl.ApprovalGrant{
			ID:               "fresh-instance",
			Scope:            hitl.ApprovalGrantScopeChat,
			ChatSessionID:    "root",
			Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: grant.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{freshTarget}}},
			ApprovedPath:     grant.ApprovedPath,
			ResolvedPath:     grant.ResolvedPath,
			Binding:          grant.Binding,
			OwnerOperationID: "checkpoint",
		}); err != nil || !created {
			t.Fatalf("fresh retained approval was refused: created=%v err=%v", created, err)
		}
		owner.Close()
		if applied := runtime.AppliedGrants("root"); len(applied) != 1 || applied[0].Binding != grant.Binding {
			t.Fatalf("fresh approval is unavailable: %+v", applied)
		}
		runtime.Close()
		testutil.FailErr(t, "close replacement service", replacement.Close())
		testutil.FailErr(t, "restore original fixture name", os.Rename(path+"-old", path))
	}
}
