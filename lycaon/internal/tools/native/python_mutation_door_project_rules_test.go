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

// TestPythonMutationDoorEnforcesEffectRulesBeforeDiskWrite verifies across both
// direct ("python") and embedded ("command") routes that ApplyFile, RemovePath,
// RenamePath, and MkdirPath evaluate EvaluateEffectRules with exact target path
// identity (without trimming legal filename characters) BEFORE touching disk,
// leaving all files unchanged on denial, while allowing mutations when permitted.
func TestPythonMutationDoorEnforcesEffectRulesBeforeDiskWrite(t *testing.T) {
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	ctx := context.Background()

	for _, initiatingTool := range []string{"python", "command"} {
		t.Run(initiatingTool, func(t *testing.T) {
			dir := t.TempDir()
			existing := filepath.Join(dir, "keep.txt")
			testutil.FailErr(t, "seed existing", os.WriteFile(existing, []byte("original\n"), 0o644))
			existingSHA := pythondocuments.SHA256Hex([]byte("original\n"))
			roots := []pythondocuments.HostRootConfig{{ID: "workspace", Dir: dir}}

			var seen []toolcontract.ReachedEffect
			deniedTC := tools.ToolContext{}
			deniedTC.Effects.EvaluateEffectRules = func(_ context.Context, effect toolcontract.ReachedEffect) error {
				seen = append(seen, effect)
				if effect.Effects.Allows(mutation) {
					return &toolrejection.ToolReject{Code: "PROJECT_DENY_WRITE", Data: map[string]any{"rule": "deny_write"}}
				}
				return nil
			}

			door := NewPythonMutationDoor(deniedTC, roots).WithOperation(initiatingTool)

			// 1. ApplyFile denied before touching disk (preserving leading space in filename).
			const spacedFile = " new.txt"
			if _, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: spacedFile},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
				Bytes:        []byte("denied\n"),
				Create:       true,
			}); toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != "PROJECT_DENY_WRITE" {
				t.Fatalf("ApplyFile err = %v, want PROJECT_DENY_WRITE", err)
			}
			if _, err := os.Stat(filepath.Join(dir, spacedFile)); !os.IsNotExist(err) {
				t.Fatalf("%q must not exist after denied ApplyFile, stat=%v", spacedFile, err)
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

			wantTargets := []string{spacedFile, "keep.txt", "moved.txt", "sub"}
			if len(seen) != len(wantTargets) {
				t.Fatalf("expected %d typed rule evaluations, got %d", len(wantTargets), len(seen))
			}
			for i, ef := range seen {
				if ef.InitiatingTool != initiatingTool || ef.TargetPath != wantTargets[i] || !ef.Effects.Allows(mutation) {
					t.Fatalf("effect[%d] = %+v, want initiating=%q target=%q mutation", i, ef, initiatingTool, wantTargets[i])
				}
			}

			// 5. Negative control: without denial rule, ApplyFile commits cleanly.
			allowedDoor := NewPythonMutationDoor(tools.ToolContext{}, roots).WithOperation(initiatingTool)
			if _, err := allowedDoor.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: spacedFile},
				BaseRevision: pythondocuments.DocumentRevision{RootID: "workspace", Absent: true},
				Bytes:        []byte("allowed\n"),
				Create:       true,
			}); err != nil {
				t.Fatalf("control ApplyFile failed: %v", err)
			}
			gotNew, err := os.ReadFile(filepath.Join(dir, spacedFile))
			testutil.FailErr(t, "read control file", err)
			if string(gotNew) != "allowed\n" {
				t.Fatalf("control file = %q, want %q", string(gotNew), "allowed\n")
			}
		})
	}
}
