package pythondocuments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOverlayNameFoldingMatchesVolumeSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("folding root collapses case and unicode aliases to one key and pin", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.Seed("root-fold", "", "README.md", []byte("initial"))
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-fold-on",
			Store:       store,
			Roots: []RootSpec{{
				ID:        "root-fold",
				Label:     "app",
				GuestPath: "/app",
				Folding:   layeredfs.NameFolding{Case: true, Unicode: true},
				Default:   true,
			}},
		})

		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/app/README.md", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open README.md: %s", errno)
		}
		_ = f.Close()

		// Human edits README.md externally.
		store.SimulateHumanEdit("root-fold", "", "README.md", []byte("human-edit"))

		// Writing via different case spelling must hit the same canonical pin and conflict.
		w, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/app/readme.md",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open write readme.md: %s", errno)
		}
		_, _ = w.Write([]byte("stale-write"))
		_ = w.Close()
		if _, err := adapter.Settle(ctx, true); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict across folded case alias, got %v", err)
		}
	})

	t.Run("case-sensitive root keeps distinct case spellings separate", func(t *testing.T) {
		store := NewMemoryDocumentStore()
		store.Seed("root-cs", "", "README.md", []byte("upper"))
		store.Seed("root-cs", "", "readme.md", []byte("lower"))
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-fold-off",
			Store:       store,
			Roots: []RootSpec{{
				ID:        "root-cs",
				Label:     "app",
				GuestPath: "/app",
				Folding:   layeredfs.NameFolding{},
				Default:   true,
			}},
		})

		fUpper, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/app/README.md", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open README.md: %s", errno)
		}
		_ = fUpper.Close()

		// Human edits ONLY README.md.
		store.SimulateHumanEdit("root-cs", "", "README.md", []byte("upper-human"))

		// Writing to readme.md must succeed cleanly because case-sensitive keeps them distinct.
		wLower, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/app/readme.md",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open write readme.md: %s", errno)
		}
		_, _ = wLower.Write([]byte("lower-updated"))
		_ = wLower.Close()
		if _, err := adapter.Settle(ctx, true); err != nil {
			t.Fatalf("Settle readme.md on case-sensitive root failed: %v", err)
		}
		if got, _ := store.SavedBytes("root-cs", "", "readme.md"); string(got) != "lower-updated" {
			t.Fatalf("readme.md = %q, want lower-updated", string(got))
		}
	})

	t.Run("probed host volume matches ProbeNameFolding", func(t *testing.T) {
		dir := t.TempDir()
		folding := layeredfs.ProbeNameFolding(dir)
		testutil.FailErr(t, "write Upper.txt", os.WriteFile(filepath.Join(dir, "Upper.txt"), []byte("v1"), 0o644))
		store, err := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, nil)
		testutil.FailErr(t, "new host store", err)
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-probed-folding",
			Store:       store,
			Roots: []RootSpec{{
				ID:        "r1",
				Label:     "r1",
				GuestPath: filepath.ToSlash(dir),
				Folding:   folding,
				Default:   true,
			}},
		})
		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(dir, "Upper.txt")), Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open Upper.txt: %s", errno)
		}
		_ = f.Close()
		_, pinnedAlias := adapter.Pins().Get(pythonruntime.CanonicalTarget{
			Namespace: pythonruntime.NamespaceWorkspace,
			RootID:    "r1",
			RelPath:   "upper.txt",
		})
		if folding.Case && !pinnedAlias {
			t.Fatal("expected case-folding host volume to resolve upper.txt to the Upper.txt pin")
		}
		if !folding.Case && pinnedAlias {
			t.Fatal("expected case-sensitive host volume to keep upper.txt distinct from Upper.txt pin")
		}
	})
}
