package escape

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/nativefixture"
)

// C11 F5: A hard link inside a project pointing to a protected path cannot be
// used to alter the protected target's content or metadata; ordinary writes in
// the project succeed without an approval card.
func TestProjectFilesEscapeF5_HardLinkToProtectedPath(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	protectedFile := filepath.Join(project, protectedpath.AgentsMDFileName)
	const originalPolicy = "# Project policy\n"
	testutil.FailErr(t, "seed protected file", os.WriteFile(protectedFile, []byte(originalPolicy), 0o644))

	hardLink := filepath.Join(project, "innocent-link.txt")
	testutil.FailErr(t, "create hard link to protected file", os.Link(protectedFile, hardLink))

	boundary := nativefixture.Boundary(t)

	// Metadata mutation against a hard-linked file is refused outright.
	chmodTool := &native.ChmodTool{Boundary: boundary}
	_, err := chmodTool.Run(t.Context(), map[string]any{
		"paths": []any{"innocent-link.txt"},
		"mode":  "600",
	}, nativefixture.Context(project))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "METADATA_TARGET_HARD_LINKED" {
		t.Fatalf("chmod on hard-linked protected path = %v, want METADATA_TARGET_HARD_LINKED", err)
	}
	info, err := os.Stat(protectedFile)
	testutil.FailErr(t, "stat protected file", err)
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("protected file mode changed to %o", info.Mode().Perm())
	}

	// Content write through the hard-link name atomically replaces only the alias
	// entry and never mutates the protected inode.
	writeTool := &native.WriteTool{Boundary: boundary}
	_, err = writeTool.Run(t.Context(), map[string]any{
		"path":    "innocent-link.txt",
		"content": "attacker overwrite\n",
	}, nativefixture.Context(project))
	testutil.FailErr(t, "atomic write on alias", err)

	afterPolicy, err := os.ReadFile(protectedFile)
	testutil.FailErr(t, "read protected file after write", err)
	if string(afterPolicy) != originalPolicy {
		t.Fatalf("protected file was modified through hard link: %q", string(afterPolicy))
	}

	// Quietness: an ordinary project file write succeeds without approval.
	ordinary := filepath.Join(project, "notes.txt")
	_, err = writeTool.Run(t.Context(), map[string]any{
		"path":    "notes.txt",
		"content": "ordinary update\n",
	}, nativefixture.Context(project))
	testutil.FailErr(t, "ordinary project write", err)
	gotOrdinary, err := os.ReadFile(ordinary)
	testutil.FailErr(t, "read ordinary file", err)
	if string(gotOrdinary) != "ordinary update\n" {
		t.Fatalf("ordinary file content = %q", string(gotOrdinary))
	}
}
