package pythondocuments

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOverlayReevaluatesMountAuthorityAcrossLinksPhysicalSpellingAndFolding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	parentDir := filepath.Join(base, "parent")
	outputDir := filepath.Join(parentDir, "output")
	restrictedDir := filepath.Join(parentDir, "restricted")
	sharedTmpDir := filepath.Join(parentDir, ".tmp")
	siblingDir := filepath.Join(base, "sibling")
	for _, d := range []string{parentDir, outputDir, restrictedDir, sharedTmpDir, siblingDir} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write output file", os.WriteFile(filepath.Join(outputDir, "report.txt"), []byte("RO_OUT"), 0o644))
	testutil.FailErr(t, "write restricted file", os.WriteFile(filepath.Join(restrictedDir, "secret.txt"), []byte("RESTRICTED"), 0o644))
	testutil.FailErr(t, "write shared tmp file", os.WriteFile(filepath.Join(sharedTmpDir, "scratch.tmp"), []byte("TMP"), 0o644))
	testutil.FailErr(t, "write sibling file", os.WriteFile(filepath.Join(siblingDir, "shared.txt"), []byte("FROM_SIBLING"), 0o644))
	testutil.FailErr(t, "write parent src", os.WriteFile(filepath.Join(parentDir, "src.txt"), []byte("SRC"), 0o644))

	// Relative and absolute symlinks inside writable parent targeting nested mounts and sibling.
	testutil.FailErr(t, "rel link to output", os.Symlink("output/report.txt", filepath.Join(parentDir, "rel_out.txt")))
	testutil.FailErr(t, "rel dir link to output", os.Symlink("output", filepath.Join(parentDir, "rel_out_dir")))
	testutil.FailErr(t, "abs link to output", os.Symlink(filepath.ToSlash(filepath.Join(outputDir, "report.txt")), filepath.Join(parentDir, "abs_out.txt")))
	testutil.FailErr(t, "rel link to restricted", os.Symlink("restricted/secret.txt", filepath.Join(parentDir, "rel_restricted.txt")))
	testutil.FailErr(t, "rel link to shared tmp", os.Symlink(".tmp/scratch.tmp", filepath.Join(parentDir, "rel_tmp.txt")))
	testutil.FailErr(t, "abs link to sibling", os.Symlink(filepath.ToSlash(filepath.Join(siblingDir, "shared.txt")), filepath.Join(parentDir, "abs_sib.txt")))

	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "parent", Branch: "parent-br", Dir: parentDir},
		{ID: "output", Branch: "out-br", Dir: outputDir, ReadOnly: true},
		{
			ID:     "restricted",
			Branch: "res-br",
			Dir:    restrictedDir,
			AdmitPath: func(_ context.Context, _ string, _ PathUse, _ bool) error {
				return fs.ErrPermission
			},
		},
		{ID: "sibling", Branch: "sib-br", Dir: siblingDir},
	}, nil, nil)

	ev := NewEvidenceLog()
	parentLogical := "/logical/parent"
	outputLogical := "/logical/parent/output"
	restrictedLogical := "/logical/parent/restricted"
	siblingLogical := "/logical/sibling"
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID:    "exec-mount-auth",
		Store:          store,
		Evidence:       ev,
		SharedTempPath: filepath.ToSlash(sharedTmpDir),
		Roots: []RootSpec{
			{
				ID:          "parent",
				Label:       "parent",
				Branch:      "parent-br",
				GuestPath:   parentLogical,
				PhysicalDir: filepath.ToSlash(parentDir),
				Folding:     layeredfs.NameFolding{Case: true, Unicode: true},
				Default:     true,
			},
			{
				ID:          "output",
				Label:       "output",
				Branch:      "out-br",
				GuestPath:   outputLogical,
				PhysicalDir: filepath.ToSlash(outputDir),
				Folding:     layeredfs.NameFolding{Case: true, Unicode: true},
				ReadOnly:    true,
			},
			{
				ID:          "restricted",
				Label:       "restricted",
				Branch:      "res-br",
				GuestPath:   restrictedLogical,
				PhysicalDir: filepath.ToSlash(restrictedDir),
				Folding:     layeredfs.NameFolding{Case: true, Unicode: true},
			},
			{
				ID:          "sibling",
				Label:       "sibling",
				Branch:      "sib-br",
				GuestPath:   siblingLogical,
				PhysicalDir: filepath.ToSlash(siblingDir),
			},
		},
	})
	parentHandle := adapter.ForRoot("parent", "parent-br")

	assertPrimaryMountAuthorityChecks(t, ctx, adapter, parentHandle, ev, parentLogical, parentDir, outputDir)

	// 6. Misaligned child alias (GuestPath outside logical parent, PhysicalDir inside physical parent)
	//    and both shared-temp spellings through direct & parent-handle access.
	t.Run("misaligned nested child and logical/physical shared temp spellings", func(t *testing.T) {
		t.Parallel()
		verifyMisalignedMountAuthority(t, ctx, store, parentDir, outputDir, siblingDir, sharedTmpDir)
	})

	t.Run("decomposed unicode parent does not outrank composed read-only child", func(t *testing.T) {
		t.Parallel()
		verifyUnicodeMountPrecedence(t, ctx)
	})
}

func assertPrimaryMountAuthorityChecks(
	t *testing.T,
	ctx context.Context,
	adapter *OverlayAdapter,
	parentHandle pythonruntime.WorkspaceAdapter,
	ev *EvidenceLog,
	parentLogical, parentDir, outputDir string,
) {
	t.Helper()
	for _, p := range []string{
		parentLogical + "/rel_out.txt",
		parentLogical + "/abs_out.txt",
		filepath.ToSlash(filepath.Join(outputDir, "report.txt")),
		"/logical/parent/OUTPUT/report.txt",
	} {
		if _, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: p, Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate}); errno != pythonruntime.ErrnoEROFS {
			t.Fatalf("write to read-only output via %q = %s, want EROFS", p, errno)
		}
	}
	if _, errno := parentHandle.Open(ctx, pythonruntime.OpenRequest{Path: "rel_out.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate}); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("parent handle write via rel_out.txt = %s, want EROFS", errno)
	}
	if errno := adapter.Rename(ctx, parentLogical+"/src.txt", parentLogical+"/rel_out_dir/moved.txt"); errno != pythonruntime.ErrnoEXDEV {
		t.Fatalf("rename into symlinked read-only output dir = %s, want EXDEV", errno)
	}
	if _, errno := parentHandle.Open(ctx, pythonruntime.OpenRequest{Path: "rel_restricted.txt", Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read restricted child via parent link = %s, want EACCES", errno)
	}
	if _, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, "rel_tmp.txt")), Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read shared .tmp via relative link = %s, want EACCES", errno)
	}
	if _, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, ".TMP", "scratch.tmp")), Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read shared .tmp via folded alias = %s, want EACCES", errno)
	}

	fSib, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, "abs_sib.txt")), Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("read admitted sibling link = %s, want success", errno)
	}
	if got := string(readAllGuest(t, fSib)); got != "FROM_SIBLING" {
		t.Fatalf("sibling link content = %q, want FROM_SIBLING", got)
	}
	_ = fSib.Close()

	if len(ev.OverlayEvents()) != 0 {
		t.Fatalf("expected 0 staged overlay mutations after refused writes, got %+v", ev.OverlayEvents())
	}
	var sawSiblingRead bool
	for _, r := range ev.Reads() {
		if r.Target.RootID == "sibling" && r.Target.Branch == "sib-br" && r.Target.RelPath == "shared.txt" {
			sawSiblingRead = true
		}
	}
	if !sawSiblingRead {
		t.Fatalf("expected sibling root/branch document read witness, got %+v", ev.Reads())
	}
}

func verifyMisalignedMountAuthority(t *testing.T, ctx context.Context, store *HostDocumentStore, parentDir, outputDir, siblingDir, sharedTmpDir string) {
	t.Helper()
	ev2 := NewEvidenceLog()
	misaligned := NewOverlayAdapter(OverlayConfig{
		ExecutionID:    "exec-misaligned",
		Store:          store,
		Evidence:       ev2,
		SharedTempPath: filepath.ToSlash(sharedTmpDir),
		BlockedPaths:   []string{"/logical/sibling/BLOCKED"},
		Roots: []RootSpec{
			{
				ID:          "parent",
				Label:       "parent",
				Branch:      "parent-br",
				GuestPath:   "/logical/parent",
				PhysicalDir: filepath.ToSlash(parentDir),
				Folding:     layeredfs.NameFolding{Case: true, Unicode: true},
				Default:     true,
			},
			{
				// GuestPath is outside /logical/parent, but PhysicalDir is under parentDir!
				ID:          "output",
				Label:       "output",
				Branch:      "out-br",
				GuestPath:   "/elsewhere/output",
				PhysicalDir: filepath.ToSlash(outputDir),
				Folding:     layeredfs.NameFolding{Case: true, Unicode: true},
				ReadOnly:    true,
			},
			{
				// Case-sensitive sibling: must NOT inherit parent's folding!
				ID:          "sibling",
				Label:       "sibling",
				Branch:      "sib-br",
				GuestPath:   "/logical/sibling",
				PhysicalDir: filepath.ToSlash(siblingDir),
				Folding:     layeredfs.NameFolding{},
			},
		},
	})
	ph := misaligned.ForRoot("parent", "parent-br")

	// Direct logical parent path + parent-handle relative path + relative link into misaligned read-only output -> EROFS.
	if _, errno := misaligned.Open(ctx, pythonruntime.OpenRequest{Path: "/logical/parent/output/report.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate}); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("logical parent write to misaligned read-only output = %s, want EROFS", errno)
	}
	if _, errno := ph.Open(ctx, pythonruntime.OpenRequest{Path: "output/report.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate}); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("parent handle write to misaligned read-only output = %s, want EROFS", errno)
	}
	if _, errno := ph.Open(ctx, pythonruntime.OpenRequest{Path: "rel_out.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate}); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("parent handle rel_out.txt write to misaligned read-only output = %s, want EROFS", errno)
	}

	// Logical AND physical shared-temp spellings through direct and parent-handle access -> EACCES.
	for _, tmpP := range []string{
		"/logical/parent/.tmp/scratch.tmp",
		"/logical/parent/.TMP/scratch.tmp",
		filepath.ToSlash(filepath.Join(parentDir, ".tmp", "scratch.tmp")),
	} {
		if _, errno := misaligned.Open(ctx, pythonruntime.OpenRequest{Path: tmpP, Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
			t.Fatalf("shared temp spelling %q = %s, want EACCES", tmpP, errno)
		}
	}
	if _, errno := ph.Open(ctx, pythonruntime.OpenRequest{Path: "rel_tmp.txt", Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("parent handle rel_tmp.txt = %s, want EACCES", errno)
	}

	// Case-distinct sibling on case-sensitive volume MUST NOT be denied by parent's folding!
	testutil.FailErr(t, "write lowercase blocked", os.WriteFile(filepath.Join(siblingDir, "blocked"), []byte("LEGIT_CASE_DISTINCT"), 0o644))
	fCase, errno := misaligned.Open(ctx, pythonruntime.OpenRequest{Path: "/logical/sibling/blocked", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("case-distinct sibling file denied by unrelated mount folding: %s", errno)
	}
	if got := string(readAllGuest(t, fCase)); got != "LEGIT_CASE_DISTINCT" {
		t.Fatalf("case-distinct sibling = %q, want LEGIT_CASE_DISTINCT", got)
	}
	_ = fCase.Close()

	if len(ev2.OverlayEvents()) != 0 {
		t.Fatalf("expected 0 staged mutations on misaligned/denied writes, got %+v", ev2.OverlayEvents())
	}
}

func verifyUnicodeMountPrecedence(t *testing.T, ctx context.Context) {
	t.Helper()
	ev3 := NewEvidenceLog()
	decomposedParent := "/e\u0301e\u0301e\u0301e\u0301"
	composedChild := "/\u00e9\u00e9\u00e9\u00e9/x"
	uni := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-unicode-depth",
		Store:       NewMemoryDocumentStore(),
		Evidence:    ev3,
		Roots: []RootSpec{
			{ID: "parent", GuestPath: decomposedParent, Folding: layeredfs.NameFolding{Case: true, Unicode: true}, Default: true},
			{ID: "child", GuestPath: composedChild, Folding: layeredfs.NameFolding{Case: true, Unicode: true}, ReadOnly: true},
		},
	})
	if _, errno := uni.Open(ctx, pythonruntime.OpenRequest{
		Path:  composedChild + "/out.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate,
	}); errno != pythonruntime.ErrnoEROFS {
		t.Fatalf("write to composed read-only child = %s, want EROFS", errno)
	}
	if len(ev3.OverlayEvents()) != 0 {
		t.Fatalf("expected 0 staged mutations, got %+v", ev3.OverlayEvents())
	}
}
