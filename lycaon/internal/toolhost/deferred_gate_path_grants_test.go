package toolhost_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
)

// TestDeferredGatePathGrantsReachEnforcingRuntimes verifies the production
// construction path (toolhost.NewRuntime -> *settings.DeferredGate -> SealApprovalGate):
//   - before sealing, PathGrants yields nothing and ApplyGrant is a no-op;
//   - after sealing, grants installed via ApplyGrant on the DeferredGate handle
//     are immediately observed by the write-root, read-path, and granted-path
//     enforcing runtimes, and removed on RevokeGrant.
func TestDeferredGatePathGrantsReachEnforcingRuntimes(t *testing.T) {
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
	pathSource, ok := gateHandle.(hitl.PathGrantReader)
	if !ok {
		t.Fatalf("ApprovalGate() (%T) does not implement hitl.PathGrantReader", gateHandle)
	}

	// Wire enforcing consumers before sealing, matching app/sessions/checkpoints.go boot order.
	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRootRT.SetPathGrantsSource(pathSource.PathGrants, pathgrant.AccessWrite)
	readPathRT := approvalstate.NewSandboxPathGrantRuntime()
	readPathRT.SetPathGrantsSource(pathSource.PathGrants, pathgrant.AccessRead)
	grantedRT := grantedpath.NewRuntime()
	grantedRT.SetPathGrantsSource(pathSource.PathGrants)

	root := t.TempDir()
	unsealedDir := filepath.Join(root, "before-seal")
	testutil.FailErr(t, "mkdir before-seal", os.MkdirAll(unsealedDir, 0o755))
	unsealedCanon := pathgrant.Canonical(unsealedDir)

	// Unsealed handle must yield nothing and refuse to record grants.
	if got := pathSource.PathGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed PathGrants = %+v, want empty", got)
	}
	if got := writeRootRT.SessionWriteRoots("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed writeRootRT.SessionWriteRoots = %+v, want empty", got)
	}
	if got := readPathRT.SessionWriteRoots("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed readPathRT.SessionWriteRoots = %+v, want empty", got)
	}
	if _, covered := grantedRT.Covers("chat-unsealed", "proj-1", unsealedCanon, grantedpath.ModeRead); covered {
		t.Fatalf("unsealed grantedRT.Covers = true, want false")
	}
	created, err := gateHandle.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant-unsealed",
		ChatSessionID: "chat-unsealed",
		Scope:         hitl.ApprovalGrantScopeChat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  unsealedCanon,
			Path:     &pathgrant.Path{Path: unsealedCanon, Access: pathgrant.AccessWrite, Tree: true},
		},
	})
	testutil.FailErr(t, "ApplyGrant before seal", err)
	if created {
		t.Fatal("ApplyGrant before seal returned created=true, want false")
	}
	if got := pathSource.PathGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("PathGrants after unsealed ApplyGrant = %+v, want empty", got)
	}

	// Seal the gate just as app/build_server.go does at the end of startup.
	rt.Authority.SealApprovalGate()
	if !rt.Authority.ApprovalGateSealed() {
		t.Fatal("expected ApprovalGateSealed() == true after SealApprovalGate")
	}

	// Generated matrix over access mode, tree vs exact, and chat vs project scope.
	type spec struct {
		name   string
		access pathgrant.Access
		tree   bool
		scope  hitl.ApprovalGrantScope
	}
	cases := []spec{
		{name: "chat_write_tree", access: pathgrant.AccessWrite, tree: true, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_read_tree", access: pathgrant.AccessRead, tree: true, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_read_exact", access: pathgrant.AccessRead, tree: false, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_write_exact", access: pathgrant.AccessWrite, tree: false, scope: hitl.ApprovalGrantScopeChat},
		{name: "project_write_tree", access: pathgrant.AccessWrite, tree: true, scope: hitl.ApprovalGrantScopeProject},
		{name: "project_read_tree", access: pathgrant.AccessRead, tree: true, scope: hitl.ApprovalGrantScopeProject},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := fmt.Sprintf("chat-%d", i)
			projectID := fmt.Sprintf("proj-%d", i)
			otherSession := fmt.Sprintf("chat-other-%d", i)
			otherProject := fmt.Sprintf("proj-other-%d", i)

			dir := filepath.Join(root, tc.name)
			testutil.FailErr(t, "mkdir case dir", os.MkdirAll(dir, 0o755))
			childFile := filepath.Join(dir, "child.txt")
			testutil.FailErr(t, "write child", os.WriteFile(childFile, []byte("ok"), 0o600))
			siblingFile := filepath.Join(root, tc.name+"-sibling.txt")
			testutil.FailErr(t, "write sibling", os.WriteFile(siblingFile, []byte("no"), 0o600))

			target := dir
			if !tc.tree {
				target = childFile
			}
			canonTarget := pathgrant.Canonical(target)
			canonChild := pathgrant.Canonical(childFile)
			canonSibling := pathgrant.Canonical(siblingFile)

			grantID := fmt.Sprintf("deferred-grant-%d", i)
			grant := hitl.ApprovalGrant{
				ID:    grantID,
				Title: tc.name,
				Scope: tc.scope,
				Predicate: hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath,
					Pattern:  canonTarget,
					Path: &pathgrant.Path{
						Path:   canonTarget,
						Access: tc.access,
						Tree:   tc.tree,
					},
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

			writeRoots := writeRootRT.SessionWriteRoots(sessionID, projectID)
			readRoots := readPathRT.SessionWriteRoots(sessionID, projectID)
			// Under UA04, exact file write grants project as literal write files via
			// PathGrants rather than widening SessionWriteRoots to a tree write root.
			wantWriteRoot := tc.access == pathgrant.AccessWrite && tc.tree
			wantReadRoot := tc.access == pathgrant.AccessRead

			if got := slices.Contains(writeRoots, canonTarget); got != wantWriteRoot {
				t.Fatalf("writeRootRT.SessionWriteRoots(%s,%s) contains %q = %v, want %v (roots=%v)",
					sessionID, projectID, canonTarget, got, wantWriteRoot, writeRoots)
			}
			if got := slices.Contains(readRoots, canonTarget); got != wantReadRoot {
				t.Fatalf("readPathRT.SessionWriteRoots(%s,%s) contains %q = %v, want %v (roots=%v)",
					sessionID, projectID, canonTarget, got, wantReadRoot, readRoots)
			}

			// Other session/project must not see the grant.
			if slices.Contains(writeRootRT.SessionWriteRoots(otherSession, otherProject), canonTarget) {
				t.Fatalf("other scope unexpectedly saw write root %q", canonTarget)
			}
			if slices.Contains(readPathRT.SessionWriteRoots(otherSession, otherProject), canonTarget) {
				t.Fatalf("other scope unexpectedly saw read root %q", canonTarget)
			}

			// grantedpath.Runtime must cover child for read (and write iff AccessWrite) and deny sibling.
			if _, ok := grantedRT.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); !ok {
				t.Fatalf("grantedRT.Covers(read, %q) = false, want true", canonChild)
			}
			if _, ok := grantedRT.Covers(sessionID, projectID, canonChild, grantedpath.ModeWrite); ok != (tc.access == pathgrant.AccessWrite) {
				t.Fatalf("grantedRT.Covers(write, %q) = %v, want %v", canonChild, ok, tc.access == pathgrant.AccessWrite)
			}
			if _, ok := grantedRT.Covers(sessionID, projectID, canonSibling, grantedpath.ModeRead); ok {
				t.Fatalf("grantedRT.Covers(read, sibling %q) = true, want false", canonSibling)
			}

			// Revoking through the DeferredGate handle removes access from all consumers.
			found, err := gateHandle.RevokeGrant(grantID)
			testutil.FailErr(t, "RevokeGrant", err)
			if !found {
				t.Fatalf("RevokeGrant(%s) found=false, want true", grantID)
			}
			if slices.Contains(writeRootRT.SessionWriteRoots(sessionID, projectID), canonTarget) {
				t.Fatalf("writeRootRT still contains %q after RevokeGrant", canonTarget)
			}
			if slices.Contains(readPathRT.SessionWriteRoots(sessionID, projectID), canonTarget) {
				t.Fatalf("readPathRT still contains %q after RevokeGrant", canonTarget)
			}
			if _, ok := grantedRT.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); ok {
				t.Fatalf("grantedRT still covers %q after RevokeGrant", canonChild)
			}
		})
	}
}
