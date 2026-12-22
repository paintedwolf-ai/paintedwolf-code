package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestBoundedExecutableSHA256Controls(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "fixture-bin")
	payload := []byte("deterministic-fixture-executable-payload")
	testutil.FailErr(t, "write fixture binary", os.WriteFile(file, payload, 0o755))

	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])

	if got, status := boundedExecutableSHA256(t.Context(), file, int64(len(payload))); status != "ok" || got != want {
		t.Fatalf("exact budget: got=(%q,%q), want=(%q,ok)", got, status, want)
	}
	if got, status := boundedExecutableSHA256(t.Context(), file, int64(len(payload)-1)); status != "over_budget" || got != "" {
		t.Fatalf("over budget: got=(%q,%q), want=(\"\",over_budget)", got, status)
	}
	if got, status := boundedExecutableSHA256(t.Context(), filepath.Join(dir, "missing"), 1024); status != "unavailable" || got != "" {
		t.Fatalf("missing file: got=(%q,%q), want=(\"\",unavailable)", got, status)
	}
	if got, status := boundedExecutableSHA256(t.Context(), "", 1024); status != "unavailable" || got != "" {
		t.Fatalf("empty path: got=(%q,%q), want=(\"\",unavailable)", got, status)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got, status := boundedExecutableSHA256(canceled, file, 1024); status != "canceled" || got != "" {
		t.Fatalf("canceled ctx: got=(%q,%q), want=(\"\",canceled)", got, status)
	}
}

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

	// Drive idempotence across the entire compiled command catalog using the
	// capability owner (SupportsNativeControlPlaneRead), verifying both classes.
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		t.Fatalf("ReadOnlyLanguageV1: %v", err)
	}
	var controlPlaneCount, otherCount int
	for _, spec := range catalog.Commands {
		cmd := spec.Name
		once := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, inputs)
		twice := nativeReviewPathTargets(t.Context(), tc, cmd, symlinkCwd, once)
		if !reflect.DeepEqual(once, twice) {
			t.Fatalf("%s: nativeReviewPathTargets not idempotent:\nonce:  %+v\ntwice: %+v", cmd, once, twice)
		}
		if once[2].Path != filepath.Join(canonicalScratchDir, "saved.txt") {
			t.Fatalf("%s: @scratch target = %q, want %q", cmd, once[2].Path, filepath.Join(canonicalScratchDir, "saved.txt"))
		}
		if once[3].Path != filepath.Join(symlinkCwd, "out.txt") {
			t.Fatalf("%s: write target = %q, want %q", cmd, once[3].Path, filepath.Join(symlinkCwd, "out.txt"))
		}
		if tools.SupportsNativeControlPlaneRead(cmd) {
			controlPlaneCount++
			if once[0].Path != filepath.Join(canonicalRealDir, "existing.txt") {
				t.Fatalf("%s: relative target = %q, want canonical %q", cmd, once[0].Path, filepath.Join(canonicalRealDir, "existing.txt"))
			}
			if once[1].Path != filepath.Join(canonicalRealDir, "abs.txt") {
				t.Fatalf("%s: absolute symlink target = %q, want canonical %q", cmd, once[1].Path, filepath.Join(canonicalRealDir, "abs.txt"))
			}
		} else {
			otherCount++
			if once[0].Path != filepath.Join(symlinkCwd, "existing.txt") {
				t.Fatalf("%s: relative target = %q, want %q", cmd, once[0].Path, filepath.Join(symlinkCwd, "existing.txt"))
			}
		}
	}
	if controlPlaneCount == 0 || otherCount == 0 {
		t.Fatalf("expected non-empty control-plane (%d) and non-control-plane (%d) classes", controlPlaneCount, otherCount)
	}
}
