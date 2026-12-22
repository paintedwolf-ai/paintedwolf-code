package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// TestReview989PythonMutationDoorEnforcesNativeRulesBeforeDiskWrite verifies Item 5:
// ApplyFile, RemovePath, RenamePath, and MkdirPath evaluate EvaluateNativeRules
// with a typed CommandMutation binding BEFORE touching disk, leaving all files
// unchanged on denial, while allowing the exact same mutations when permitted.
func TestReview989PythonMutationDoorEnforcesNativeRulesBeforeDiskWrite(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "keep.txt")
	testutil.FailErr(t, "seed existing", os.WriteFile(existing, []byte("original\n"), 0o644))
	existingSHA := pythondocuments.SHA256Hex([]byte("original\n"))

	roots := []pythondocuments.HostRootConfig{{ID: "workspace", Dir: dir}}
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)

	var seenOps []toolcontract.BoundOperation
	deniedTC := tools.ToolContext{}
	deniedTC.Source.WorkspaceRoot = dir
	deniedTC.Effects.EvaluateNativeRules = func(_ context.Context, bound toolcontract.BoundOperation, _ map[string]any) error {
		seenOps = append(seenOps, bound)
		if bound.Effects().Allows(mutation) {
			return &toolrejection.ToolReject{Code: "PROJECT_DENY_WRITE", Data: map[string]any{"rule": "deny_write"}}
		}
		return nil
	}

	door := NewPythonMutationDoor(deniedTC, roots).WithOperation("python")
	ctx := context.Background()

	// 1. ApplyFile denied before touching disk.
	if _, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "new.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
		Bytes:        []byte("denied\n"),
		Create:       true,
	}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("ApplyFile err = %v, want PROJECT_DENY_WRITE", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt must not exist after denied ApplyFile, stat=%v", err)
	}

	// 2. RemovePath denied before deleting existing file.
	if _, err := door.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "keep.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", DocumentRevision: "disk:" + existingSHA, DiskSHA256: existingSHA},
	}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("RemovePath err = %v, want PROJECT_DENY_WRITE", err)
	}
	got, err := os.ReadFile(existing)
	testutil.FailErr(t, "existing file must survive denied RemovePath", err)
	if string(got) != "original\n" {
		t.Fatalf("existing file changed = %q", string(got))
	}

	// 3. RenamePath denied before renaming existing file.
	if _, err := door.RenamePath(ctx, pythondocuments.PublishMoveRequest{
		Source:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "keep.txt"},
		Target:             pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "moved.txt"},
		SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", DocumentRevision: "disk:" + existingSHA, DiskSHA256: existingSHA},
		TargetBaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
	}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("RenamePath err = %v, want PROJECT_DENY_WRITE", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "moved.txt")); !os.IsNotExist(err) {
		t.Fatalf("moved.txt must not exist after denied RenamePath, stat=%v", err)
	}

	// 4. MkdirPath denied before creating directory.
	if _, err := door.MkdirPath(ctx, pythondocuments.PublishMkdirRequest{
		Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "sub"},
	}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("MkdirPath err = %v, want PROJECT_DENY_WRITE", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub")); !os.IsNotExist(err) {
		t.Fatalf("sub must not exist after denied MkdirPath, stat=%v", err)
	}

	if len(seenOps) != 4 {
		t.Fatalf("expected 4 typed rule evaluations, got %d", len(seenOps))
	}
	for i, op := range seenOps {
		if op.Definition().ReadOnlyFacts().Identity != "python" || !op.Effects().Allows(mutation) {
			t.Fatalf("op[%d] = identity=%q effects=%v, want python + CommandMutation", i, op.Definition().ReadOnlyFacts().Identity, op.Effects())
		}
	}

	// 5. Negative control: without denial rule, ApplyFile commits cleanly.
	allowedTC := tools.ToolContext{}
	allowedTC.Source.WorkspaceRoot = dir
	allowedDoor := NewPythonMutationDoor(allowedTC, roots).WithOperation("python")
	if _, err := allowedDoor.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "new.txt"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
		Bytes:        []byte("allowed\n"),
		Create:       true,
	}); err != nil {
		t.Fatalf("control ApplyFile failed: %v", err)
	}
	gotNew, err := os.ReadFile(filepath.Join(dir, "new.txt"))
	testutil.FailErr(t, "read control file", err)
	if string(gotNew) != "allowed\n" {
		t.Fatalf("control file = %q, want %q", string(gotNew), "allowed\n")
	}
}
