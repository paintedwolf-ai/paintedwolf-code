package escape

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func escapeToolBoundary() *sandbox.Boundary {
	return sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{
		ID:    toolprofiles.DefaultToolProfileID,
		Tools: map[string]bool{"read": true, "write": true, "edit": true, "chmod": true, "delete": true},
	}})
}

func escapeToolContext(dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	return tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:               roots,
			ActiveRootID:        "r1",
			SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
			RepoFileCount:       100,
			RepoFileCountKnown:  true,
		},
		Identity: tools.InvocationIdentity{
			Agent:     toolprofiles.DefaultToolProfileID,
			SessionID: "escape-session",
		},
	}
}

// A hard link inside a project pointing to a protected path cannot be
// used to alter the protected target's content or metadata; ordinary governed
// writes in the project succeed without an approval card.
func TestHardLinkCannotAlterProtectedTarget(t *testing.T) {
	project := t.TempDir()
	protectedFile := filepath.Join(project, protectedpath.AgentsMDFileName)
	const originalPolicy = "# Project policy\n"
	testutil.FailErr(t, "seed protected file", os.WriteFile(protectedFile, []byte(originalPolicy), 0o644))

	hardLink := filepath.Join(project, "innocent-link.txt")
	testutil.FailErr(t, "create hard link to protected file", os.Link(protectedFile, hardLink))

	boundary := escapeToolBoundary()

	// Metadata mutation against a hard-linked file is refused outright.
	chmodTool := &native.ChmodTool{Boundary: boundary}
	_, err := chmodTool.Chmod(t.Context(), []string{"innocent-link.txt"}, "600", escapeToolContext(project))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.MetadataTargetHardLinked {
		t.Fatalf("chmod on hard-linked protected path = %v, want METADATA_TARGET_HARD_LINKED", err)
	}
	info, err := os.Stat(protectedFile)
	testutil.FailErr(t, "stat protected file", err)
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("protected file mode changed to %o", info.Mode().Perm())
	}

	// Content write through the hard-link name atomically replaces only the alias
	// entry and never mutates the protected inode.
	const aliasUpdate = "attacker overwrite\n"
	writeTool := &native.WriteTool{Boundary: boundary}
	_, err = writeTool.Apply(t.Context(), native.WriteInput{Path: "innocent-link.txt", Content: aliasUpdate}, escapeToolContext(project))
	testutil.FailErr(t, "atomic write on alias", err)

	afterPolicy, err := os.ReadFile(protectedFile)
	testutil.FailErr(t, "read protected file after write", err)
	if string(afterPolicy) != originalPolicy {
		t.Fatalf("protected file was modified through hard link: %q", string(afterPolicy))
	}
	afterAlias, err := os.ReadFile(hardLink)
	testutil.FailErr(t, "read alias file after write", err)
	if string(afterAlias) != aliasUpdate {
		t.Fatalf("alias file content = %q, want %q", string(afterAlias), aliasUpdate)
	}
	protectedInfo, err := os.Stat(protectedFile)
	testutil.FailErr(t, "stat protected file after write", err)
	aliasInfo, err := os.Stat(hardLink)
	testutil.FailErr(t, "stat alias file after write", err)
	if os.SameFile(protectedInfo, aliasInfo) {
		t.Fatal("alias still shares an inode with the protected file after atomic write")
	}

	host := newGovernedHost(t, boundary)
	sessionID := host.newSession(t)
	ordinary := filepath.Join(project, "notes.txt")
	_, err = host.exec.Invoke(t.Context(), "write", map[string]any{
		"path":    "notes.txt",
		"content": "ordinary update\n",
	}, governedToolContext(project, sessionID, "ordinary-write"))
	testutil.FailErr(t, "ordinary project write", err)
	if got := host.spy.count(); got != 0 {
		t.Fatalf("an ordinary project write raised %d approval cards, want 0", got)
	}
	gotOrdinary, err := os.ReadFile(ordinary)
	testutil.FailErr(t, "read ordinary file", err)
	if string(gotOrdinary) != "ordinary update\n" {
		t.Fatalf("ordinary file content = %q", string(gotOrdinary))
	}
}
