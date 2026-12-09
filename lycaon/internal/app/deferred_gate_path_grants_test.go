package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/grantedpath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestBuildWiresDeferredGatePathGrantsToEnforcingRuntimes boots the real app
// via Build and verifies production wiring end-to-end without hand-wiring any
// runtime:
//   - an unsealed *settings.DeferredGate yields nothing and refuses ApplyGrant;
//   - after Build seals the gate, grants applied through the built app's
//     approval gate reach the SandboxWriteRoot, SandboxReadPath, and
//     GrantedPath runtimes that Build/WireCheckpoints wired, remain isolated by
//     session and project, and disappear on RevokeGrant.
func TestBuildWiresDeferredGatePathGrantsToEnforcingRuntimes(t *testing.T) {
	// First verify an unsealed DeferredGate handle yields nothing before seal.
	unsealedStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "unsealed-approvals.yaml"))
	testutil.FailErr(t, "open unsealed approval store", err)
	_, unsealed := settings.NewGateBuilder(unsealedStore)

	root := t.TempDir()
	unsealedDir := filepath.Join(root, "before-seal")
	testutil.FailErr(t, "mkdir before-seal", os.MkdirAll(unsealedDir, 0o755))
	unsealedCanon := pathgrant.Canonical(unsealedDir)

	if got := unsealed.PathGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("unsealed PathGrants = %+v, want empty", got)
	}
	created, err := unsealed.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant-unsealed",
		Title:         "before-seal",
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
	if got := unsealed.PathGrants("chat-unsealed", "proj-1"); len(got) != 0 {
		t.Fatalf("PathGrants after unsealed ApplyGrant = %+v, want empty", got)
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

	if built.Sessions == nil || built.Sessions.SandboxWriteRoot == nil || built.Sessions.SandboxReadPath == nil || built.Sessions.GrantedPath == nil {
		t.Fatalf("built Sessions missing path runtimes: %+v", built.Sessions)
	}
	gateHandle := built.Sessions.ApprovalGate
	deferred, ok := gateHandle.(*settings.DeferredGate)
	if !ok {
		t.Fatalf("built Sessions.ApprovalGate = %T, want *settings.DeferredGate", gateHandle)
	}
	if !deferred.Sealed() {
		t.Fatal("expected built DeferredGate to be sealed")
	}

	runtimes := deferredGateRuntimes{
		gate:      gateHandle,
		writeRoot: built.Sessions.SandboxWriteRoot,
		readPath:  built.Sessions.SandboxReadPath,
		granted:   built.Sessions.GrantedPath,
	}
	cases := []deferredGateGrantCase{
		{name: "chat_write_tree", access: pathgrant.AccessWrite, tree: true, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_read_tree", access: pathgrant.AccessRead, tree: true, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_read_exact", access: pathgrant.AccessRead, tree: false, scope: hitl.ApprovalGrantScopeChat},
		{name: "chat_write_exact", access: pathgrant.AccessWrite, tree: false, scope: hitl.ApprovalGrantScopeChat},
		{name: "project_write_tree", access: pathgrant.AccessWrite, tree: true, scope: hitl.ApprovalGrantScopeProject},
		{name: "project_read_tree", access: pathgrant.AccessRead, tree: true, scope: hitl.ApprovalGrantScopeProject},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runtimes.checkGrantLifecycle(t, root, i, tc) })
	}
}

// deferredGateRuntimes are the approval gate and the path runtimes Build wires to it.
type deferredGateRuntimes struct {
	gate      hitl.ApprovalGate
	writeRoot *approvalstate.SandboxPathGrantRuntime
	readPath  *approvalstate.SandboxPathGrantRuntime
	granted   *grantedpath.Runtime
}

type deferredGateGrantCase struct {
	name   string
	access pathgrant.Access
	tree   bool
	scope  hitl.ApprovalGrantScope
}

// checkGrantLifecycle applies one grant through the built gate, checks every
// consumer sees exactly that grant in its own scope, then revokes it.
func (r deferredGateRuntimes) checkGrantLifecycle(t *testing.T, root string, i int, tc deferredGateGrantCase) {
	t.Helper()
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

	created, err := r.gate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant", err)
	if !created {
		t.Fatalf("ApplyGrant(%s) created=false, want true", grantID)
	}

	writeRoots := r.writeRoot.SessionWriteRoots(sessionID, projectID)
	readRoots := r.readPath.SessionWriteRoots(sessionID, projectID)
	// Exact write grants keep file scope and never become subtree write roots.
	wantWriteRoot := tc.access == pathgrant.AccessWrite && tc.tree
	wantExactWrite := tc.access == pathgrant.AccessWrite && !tc.tree
	wantReadRoot := tc.access == pathgrant.AccessRead

	if got := slices.Contains(writeRoots, canonTarget); got != wantWriteRoot {
		t.Fatalf("r.writeRoot.SessionWriteRoots(%s,%s) contains %q = %v, want %v (roots=%v)",
			sessionID, projectID, canonTarget, got, wantWriteRoot, writeRoots)
	}
	if got := hasExactWriteGrant(r.writeRoot.SessionExactWriteGrants(sessionID, projectID), canonTarget); got != wantExactWrite {
		t.Fatalf("r.writeRoot.SessionExactWriteGrants(%s,%s) has %q = %v, want %v", sessionID, projectID, canonTarget, got, wantExactWrite)
	}
	// A tree read root carries a trailing separator.
	wantReadEntry := canonTarget
	if tc.tree {
		wantReadEntry += string(filepath.Separator)
	}
	if got := slices.Contains(readRoots, wantReadEntry); got != wantReadRoot {
		t.Fatalf("r.readPath.SessionWriteRoots(%s,%s) contains %q = %v, want %v (roots=%v)",
			sessionID, projectID, wantReadEntry, got, wantReadRoot, readRoots)
	}

	// Other session/project must not see the grant.
	if slices.Contains(r.writeRoot.SessionWriteRoots(otherSession, otherProject), canonTarget) {
		t.Fatalf("other scope unexpectedly saw write root %q", canonTarget)
	}
	if slices.Contains(r.readPath.SessionWriteRoots(otherSession, otherProject), wantReadEntry) {
		t.Fatalf("other scope unexpectedly saw read root %q", wantReadEntry)
	}

	// grantedpath.Runtime must cover child for read (and write iff AccessWrite) and deny sibling.
	if _, ok := r.granted.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); !ok {
		t.Fatalf("r.granted.Covers(read, %q) = false, want true", canonChild)
	}
	if _, ok := r.granted.Covers(sessionID, projectID, canonChild, grantedpath.ModeWrite); ok != (tc.access == pathgrant.AccessWrite) {
		t.Fatalf("r.granted.Covers(write, %q) = %v, want %v", canonChild, ok, tc.access == pathgrant.AccessWrite)
	}
	if _, ok := r.granted.Covers(sessionID, projectID, canonSibling, grantedpath.ModeRead); ok {
		t.Fatalf("r.granted.Covers(read, sibling %q) = true, want false", canonSibling)
	}

	// Revoking through the built app's approval gate removes access from all consumers.
	found, err := r.gate.RevokeGrant(grantID)
	testutil.FailErr(t, "RevokeGrant", err)
	if !found {
		t.Fatalf("RevokeGrant(%s) found=false, want true", grantID)
	}
	if slices.Contains(r.writeRoot.SessionWriteRoots(sessionID, projectID), canonTarget) {
		t.Fatalf("writeRootRT still contains %q after RevokeGrant", canonTarget)
	}
	if slices.Contains(r.readPath.SessionWriteRoots(sessionID, projectID), wantReadEntry) {
		t.Fatalf("readPathRT still contains %q after RevokeGrant", wantReadEntry)
	}
	if hasExactWriteGrant(r.writeRoot.SessionExactWriteGrants(sessionID, projectID), canonTarget) {
		t.Fatalf("writeRootRT still has exact write grant %q after RevokeGrant", canonTarget)
	}
	if _, ok := r.granted.Covers(sessionID, projectID, canonChild, grantedpath.ModeRead); ok {
		t.Fatalf("grantedRT still covers %q after RevokeGrant", canonChild)
	}
}

func hasExactWriteGrant(grants []confine.ProtectedPathGrant, path string) bool {
	return slices.ContainsFunc(grants, func(grant confine.ProtectedPathGrant) bool {
		return !grant.Subtree && grant.ApprovedPath == path
	})
}
