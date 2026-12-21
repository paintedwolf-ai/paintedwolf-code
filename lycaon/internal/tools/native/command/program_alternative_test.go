package command

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestNativeReviewPathTargetsIsIdempotentUnderSymlinkedCwd(t *testing.T) {
	t.Parallel()

	// Create a real symlinked working directory (mirroring /tmp -> /private/tmp
	// on macOS) so ExactControlPlaneReadPath exercises real symlink canonicalization.
	realDir := t.TempDir()
	canonicalRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(realDir): %v", err)
	}
	linkParent := t.TempDir()
	symlinkCwd := filepath.Join(linkParent, "cwd-link")
	if err := os.Symlink(canonicalRealDir, symlinkCwd); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	scratchDir := t.TempDir()
	canonicalScratchDir, err := filepath.EvalSymlinks(scratchDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(scratchDir): %v", err)
	}

	tc := tools.ToolContext{
		Host: tools.InvocationHost{
			SessionScratchDir: canonicalScratchDir,
		},
		Files: tools.InvocationFiles{
			ResolveProtectedAttachment: func(_ context.Context, raw string) (string, error) {
				if raw == "@scratch/saved.txt" {
					return filepath.Join(canonicalScratchDir, "saved.txt"), nil
				}
				return "", nil
			},
		},
	}

	inputs := []commandprogram.PathTarget{
		{Path: "existing.txt", Write: false},
		{Path: filepath.Join(symlinkCwd, "abs.txt"), Write: false},
		{Path: "@scratch/saved.txt", Write: false},
		{Path: "out.txt", Write: true},
	}

	// Control-plane read commands (cat, head, tail, nl) must canonicalize on the
	// first call and remain strictly idempotent on repeated calls.
	for _, cmd := range []string{"cat", "head", "tail", "nl"} {
		once := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, inputs)
		twice := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, once)
		if !reflect.DeepEqual(once, twice) {
			t.Fatalf("%s: nativeReviewPathTargets not idempotent:\nonce:  %+v\ntwice: %+v", cmd, once, twice)
		}
		if once[0].Path != filepath.Join(canonicalRealDir, "existing.txt") {
			t.Fatalf("%s: relative target = %q, want canonical %q", cmd, once[0].Path, filepath.Join(canonicalRealDir, "existing.txt"))
		}
		if once[1].Path != filepath.Join(canonicalRealDir, "abs.txt") {
			t.Fatalf("%s: absolute symlink target = %q, want canonical %q", cmd, once[1].Path, filepath.Join(canonicalRealDir, "abs.txt"))
		}
		if once[2].Path != filepath.Join(canonicalScratchDir, "saved.txt") {
			t.Fatalf("%s: @scratch target = %q, want %q", cmd, once[2].Path, filepath.Join(canonicalScratchDir, "saved.txt"))
		}
		if once[3].Path != filepath.Join(symlinkCwd, "out.txt") {
			t.Fatalf("%s: write target = %q, want %q", cmd, once[3].Path, filepath.Join(symlinkCwd, "out.txt"))
		}
	}

	// Non-control-plane commands (grep, ls) must also stay idempotent without
	// invoking control-plane read canonicalization.
	for _, cmd := range []string{"grep", "ls"} {
		once := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, inputs)
		twice := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, once)
		if !reflect.DeepEqual(once, twice) {
			t.Fatalf("%s: nativeReviewPathTargets not idempotent:\nonce:  %+v\ntwice: %+v", cmd, once, twice)
		}
		if once[0].Path != filepath.Join(symlinkCwd, "existing.txt") {
			t.Fatalf("%s: relative target = %q, want %q", cmd, once[0].Path, filepath.Join(symlinkCwd, "existing.txt"))
		}
	}
}
