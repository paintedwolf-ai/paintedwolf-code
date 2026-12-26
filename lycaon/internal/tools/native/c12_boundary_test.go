package native

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func newNativeBoundaryFixture(t *testing.T) (root string, outside string, boundary *sandbox.Boundary, tctx tools.ToolContext) {
	t.Helper()
	root = t.TempDir()
	outside = t.TempDir()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	boundary = sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	tctx = tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}},
		},
	}
	return root, outside, boundary, tctx
}

func TestCopyPreserveMetadataBoundary(t *testing.T) {
	t.Parallel()
	root, outside, boundary, tctx := newNativeBoundaryFixture(t)

	src := filepath.Join(root, "src.txt")
	testutil.FailErr(t, "write src", os.WriteFile(src, []byte("hello"), 0o640))
	outsideFile := filepath.Join(outside, "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("secret"), 0o600))
	testutil.FailErr(t, "symlink escape src", os.Symlink(outsideFile, filepath.Join(root, "escape-src.txt")))
	testutil.FailErr(t, "symlink escape dst", os.Symlink(outsideFile, filepath.Join(root, "escape-dst.txt")))

	copyTool := &CopyTool{Boundary: boundary}

	// Positive control: copy with Preserve=true succeeds inside root.
	res, err := copyTool.Copy(t.Context(), CopyInput{
		Pairs:    []FilePair{{From: "src.txt", To: "dst.txt"}},
		Preserve: true,
	}, tctx)
	testutil.FailErr(t, "copy with preserve inside root", err)
	if len(res.Copied) != 1 {
		t.Fatalf("copied = %+v, want 1 entry", res.Copied)
	}
	got, err := os.ReadFile(filepath.Join(root, "dst.txt"))
	testutil.FailErr(t, "read dst", err)
	if string(got) != "hello" {
		t.Fatalf("dst content = %q, want %q", got, "hello")
	}

	// Negative 1: parent traversal source is refused.
	if _, err := copyTool.Copy(t.Context(), CopyInput{
		Pairs:    []FilePair{{From: "../" + filepath.Base(outside) + "/secret.txt", To: "stolen.txt"}},
		Preserve: true,
	}, tctx); err == nil {
		t.Fatal("Copy admitted parent-traversal source")
	}

	// Negative 2: symlink-escaping source is refused.
	if _, err := copyTool.Copy(t.Context(), CopyInput{
		Pairs:    []FilePair{{From: "escape-src.txt", To: "stolen2.txt"}},
		Preserve: true,
	}, tctx); err == nil {
		t.Fatal("Copy admitted symlink-escaping source")
	}

	// Negative 3: symlink-escaping destination is refused and outside file stays intact.
	if _, err := copyTool.Copy(t.Context(), CopyInput{
		Pairs:    []FilePair{{From: "src.txt", To: "escape-dst.txt"}},
		Preserve: true,
	}, tctx); err == nil {
		t.Fatal("Copy admitted symlink-escaping destination")
	}
	stillOutside, err := os.ReadFile(outsideFile)
	testutil.FailErr(t, "read outside after copy refusal", err)
	if string(stillOutside) != "secret" {
		t.Fatalf("outside file mutated: %q", stillOutside)
	}
}

func TestSourceWriteDoorsBoundary(t *testing.T) {
	t.Parallel()
	root, outside, boundary, tctx := newNativeBoundaryFixture(t)

	outsideFile := filepath.Join(outside, "victim.txt")
	testutil.FailErr(t, "write outside victim", os.WriteFile(outsideFile, []byte("keep"), 0o600))
	escapeLink := filepath.Join(root, "escape-link.txt")
	testutil.FailErr(t, "symlink escape", os.Symlink(outsideFile, escapeLink))

	// 1. setAsideUnversionedFile: refuses/skips non-regular symlink without touching external target.
	mut := agentMutation{
		Op:         api.SourceChangeOpWrite,
		AbsPath:    escapeLink,
		BeforeSize: sourceblob.MaxRevisionContentBytes + 1,
	}
	target := mutationTarget{Abs: escapeLink, Location: fseffect.Location{Root: root, Rel: "escape-link.txt"}}
	approved, err := admitMutation(t.Context(), tctx, target)
	testutil.FailErr(t, "admit replacement at link location", err)
	if err := setAsideUnversionedFile(t.Context(), tctx, approved, &mut); err != nil {
		t.Fatalf("setAsideUnversionedFile(symlink) unexpected err = %v", err)
	}
	if mut.Op != api.SourceChangeOpWrite {
		t.Fatalf("setAsideUnversionedFile mutated op on symlink: %v", mut.Op)
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "keep" {
		t.Fatalf("outside file altered by setAsideUnversionedFile: data=%q err=%v", data, err)
	}

	// 2. DeleteTool / removeAgentPath: positive removes in-root file; negative refuses outside traversal.
	delFile := filepath.Join(root, "to-delete.txt")
	testutil.FailErr(t, "write to-delete", os.WriteFile(delFile, []byte("bye"), 0o600))
	delTool := &DeleteTool{Boundary: boundary}
	delRes, err := delTool.Delete(t.Context(), DeleteInput{Paths: []string{"to-delete.txt"}}, tctx)
	testutil.FailErr(t, "delete in-root file", err)
	if len(delRes.Deleted) != 1 {
		t.Fatalf("deleted = %+v, want 1", delRes.Deleted)
	}
	if _, err := os.Stat(delFile); !os.IsNotExist(err) {
		t.Fatalf("expected %s deleted, stat err = %v", delFile, err)
	}
	if _, err := delTool.Delete(t.Context(), DeleteInput{Paths: []string{"../" + filepath.Base(outside) + "/victim.txt"}}, tctx); err == nil {
		t.Fatal("DeleteTool admitted parent-traversal path outside root")
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside victim deleted: %v", err)
	}

	// 3. MoveTool / renameAgentEntry: positive relocates in-root file; negative refuses traversal/escape.
	mvSrc := filepath.Join(root, "mv-src.txt")
	testutil.FailErr(t, "write mv-src", os.WriteFile(mvSrc, []byte("move-me"), 0o600))
	mvTool := &MoveTool{Boundary: boundary}
	mvRes, err := mvTool.Move(t.Context(), MoveInput{
		Pairs: []FilePair{{From: "mv-src.txt", To: "mv-dst.txt"}},
	}, tctx)
	testutil.FailErr(t, "move in-root file", err)
	if len(mvRes.Moved) != 1 {
		t.Fatalf("moved = %+v, want 1", mvRes.Moved)
	}
	if _, err := mvTool.Move(t.Context(), MoveInput{
		Pairs: []FilePair{{From: "mv-dst.txt", To: "../" + filepath.Base(outside) + "/escaped.txt"}},
	}, tctx); err == nil {
		t.Fatal("MoveTool admitted parent-traversal destination outside root")
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaped file created outside root: stat err = %v", err)
	}
}
