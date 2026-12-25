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
		t.Parallel()
		verifyFoldingCollapsesAliases(t, ctx)
	})
	t.Run("case-sensitive root keeps distinct case spellings separate", func(t *testing.T) {
		t.Parallel()
		verifyCaseSensitiveKeepsDistinct(t, ctx)
	})
	t.Run("probed host volume matches ProbeNameFolding", func(t *testing.T) {
		t.Parallel()
		verifyProbedHostVolumeFolding(t, ctx)
	})
	t.Run("staged creates follow actual volume folding and preserve whitespace through settlement and reopen", func(t *testing.T) {
		t.Parallel()
		verifyStagedCreatesFollowVolumeFolding(t, ctx)
	})
}

func verifyFoldingCollapsesAliases(t *testing.T, ctx context.Context) {
	t.Helper()
	store := NewMemoryDocumentStore()
	store.SetSaved("root-fold", "", "README.md", []byte("initial"), 0o644)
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
	if _, err := publishChanges(ctx, adapter); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict across folded case alias, got %v", err)
	}
}

func verifyCaseSensitiveKeepsDistinct(t *testing.T, ctx context.Context) {
	t.Helper()
	store := NewMemoryDocumentStore()
	store.SetSaved("root-cs", "", "README.md", []byte("upper"), 0o644)
	store.SetSaved("root-cs", "", "readme.md", []byte("lower"), 0o644)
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
	if _, err := publishChanges(ctx, adapter); err != nil {
		t.Fatalf("Settle readme.md on case-sensitive root failed: %v", err)
	}
	if got, _ := store.SavedBytes("root-cs", "", "readme.md"); string(got) != "lower-updated" {
		t.Fatalf("readme.md = %q, want lower-updated", string(got))
	}
}

func verifyProbedHostVolumeFolding(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := t.TempDir()
	folding := layeredfs.ProbeNameFolding(dir)
	testutil.FailErr(t, "write Upper.txt", os.WriteFile(filepath.Join(dir, "Upper.txt"), []byte("v1"), 0o644))
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, nil)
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
}

func verifyStagedCreatesFollowVolumeFolding(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := t.TempDir()
	folding := layeredfs.ProbeNameFolding(dir)
	door := &testMutationDoor{rootDir: dir}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "r1", Dir: dir}}, nil, door)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-probed-staged-create",
		Store:       store,
		Roots: []RootSpec{{
			ID:        "r1",
			Label:     "r1",
			GuestPath: filepath.ToSlash(dir),
			Folding:   folding,
			Default:   true,
		}},
	})
	root := adapter.ForRoot("r1", "")

	// Stage a create with uppercase spelling and a byte-significant whitespace filename.
	w1, errno := root.Open(ctx, pythonruntime.OpenRequest{
		Path:  "StagedNew.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("create StagedNew.txt: %s", errno)
	}
	if _, errno := w1.Write([]byte("staged-upper")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("write StagedNew.txt: %s", errno)
	}
	_ = w1.Close()

	wSpace, errno := root.Open(ctx, pythonruntime.OpenRequest{
		Path:  "trail-space ",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("create 'trail-space ': %s", errno)
	}
	if _, errno := wSpace.Write([]byte("space-payload")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("write 'trail-space ': %s", errno)
	}
	_ = wSpace.Close()

	if folding.Case {
		// On a folding volume (macOS APFS), reading the lowercase alias observes the staged create.
		rAlias, errno := root.Open(ctx, pythonruntime.OpenRequest{Path: "stagednew.txt", Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("folding volume read stagednew.txt: %s", errno)
		}
		got := readAllGuest(t, rAlias)
		_ = rAlias.Close()
		if string(got) != "staged-upper" {
			t.Fatalf("folding alias read = %q, want staged-upper", string(got))
		}
	} else {
		// On a case-sensitive volume (Linux), distinct case creates survive independently.
		wLower, errno := root.Open(ctx, pythonruntime.OpenRequest{
			Path:  "stagednew.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("case-sensitive create stagednew.txt: %s", errno)
		}
		if _, errno := wLower.Write([]byte("staged-lower")); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("write stagednew.txt: %s", errno)
		}
		_ = wLower.Close()
	}

	report, err := publishChanges(ctx, adapter)
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if len(report.Published) < 2 {
		t.Fatalf("expected published staged creates, got %+v", report.Published)
	}

	// Verify actual trailing-whitespace filename in directory listing, settlement, and reopen on disk.
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read directory entries", err)
	foundSpace := false
	for _, e := range entries {
		if e.Name() == "trail-space " {
			foundSpace = true
		}
	}
	if !foundSpace {
		t.Fatalf("expected exact 'trail-space ' in directory listing")
	}
	reopened, err := os.ReadFile(filepath.Join(dir, "trail-space "))
	if err != nil || string(reopened) != "space-payload" {
		t.Fatalf("reopened 'trail-space ' = %q (err=%v), want space-payload", string(reopened), err)
	}
	if !folding.Case {
		uBytes, err := os.ReadFile(filepath.Join(dir, "StagedNew.txt"))
		if err != nil || string(uBytes) != "staged-upper" {
			t.Fatalf("StagedNew.txt = %q (err=%v)", string(uBytes), err)
		}
		lBytes, err := os.ReadFile(filepath.Join(dir, "stagednew.txt"))
		if err != nil || string(lBytes) != "staged-lower" {
			t.Fatalf("stagednew.txt = %q (err=%v)", string(lBytes), err)
		}
	}
}

// Continuing after a stop has no overlay. ExpectedRevisions must use the key
// saved with each step so a new mixed-case file matches itself on a
// case-folding root while distinct cases stay separate on an exact root.
func TestExpectedRevisionsUsesSavedStepKeyWithoutOverlay(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name         string
		caseFold     bool
		expectShared bool
	}{
		{name: "case_folding_root", caseFold: true, expectShared: true},
		{name: "exact_root", caseFold: false, expectShared: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemoryDocumentStore()
			adapter := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "exec-step-key-" + tc.name,
				Store:       store,
				Roots: []RootSpec{{
					ID:        "r1",
					Label:     "app",
					GuestPath: "/app",
					Folding:   layeredfs.NameFolding{Case: tc.caseFold},
					Default:   true,
				}},
			})
			f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
				Path:  "/app/Report.txt",
				Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
			})
			if errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Open Report.txt: %s", errno)
			}
			_, _ = f.Write([]byte("hello\n"))
			_ = f.Close()
			if errno := adapter.SetTimes(ctx, "/app/report.txt", nil, nil); errno != pythonruntime.ErrnoSuccess && tc.caseFold {
				t.Fatalf("SetTimes report.txt on case-folding root: %s", errno)
			}
			mutations := adapter.SnapshotMutations()
			if len(mutations) == 0 || mutations[0].TargetKey == "" {
				t.Fatalf("expected TargetKey saved on mutation, got %+v", mutations)
			}

			// Simulate resume after a stop: overlay is nil.
			expected := ExpectRevisions(store, nil, mutations, nil)
			committed := DocumentRevision{RootID: "r1", DiskSHA256: "sha-created"}
			_, landing := expected.Begin(ctx, mutations[0])
			landing.Entries(committed, false)

			// Step 2 on the same file with folded case: on a case-folding root
			// the saved TargetKey matches step 1; on an exact root it does not.
			probeTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "report.txt"}
			probe := StagedFileMutation{
				Operation: opSetTimes,
				Target:    probeTarget,
				TargetKey: canonicalKeyString(adapter.pins.keyOf(probeTarget)),
			}
			prepared, _ := expected.Begin(ctx, probe)
			if tc.expectShared && prepared.BaseRevision.DiskSHA256 != committed.DiskSHA256 {
				t.Fatalf("case-folding resume missed step 1 revision: got %+v, want %+v", prepared.BaseRevision, committed)
			}
			if !tc.expectShared && prepared.BaseRevision.DiskSHA256 == committed.DiskSHA256 {
				t.Fatalf("exact-root resume folded report.txt onto Report.txt: %+v", prepared.BaseRevision)
			}
			// On an exact root, matching exact case still finds step 1.
			exactProbe := StagedFileMutation{
				Operation: opSetTimes,
				Target:    mutations[0].Target,
				TargetKey: mutations[0].TargetKey,
			}
			exactPrepared, _ := expected.Begin(ctx, exactProbe)
			if exactPrepared.BaseRevision.DiskSHA256 != committed.DiskSHA256 {
				t.Fatalf("exact-case resume missed step 1 revision: got %+v, want %+v", exactPrepared.BaseRevision, committed)
			}
		})
	}
}
