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
			AdmitPath: func(_ context.Context, _ string, _ bool, _ bool) error {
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

	// 1. Writes through relative link, absolute link, parent handle, physical spelling, and folding alias into read-only output MUST fail with EROFS.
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

	// 2. Rename across mount boundary via symlinked directory MUST fail with EXDEV/EROFS.
	if errno := adapter.Rename(ctx, parentLogical+"/src.txt", parentLogical+"/rel_out_dir/moved.txt"); errno != pythonruntime.ErrnoEXDEV {
		t.Fatalf("rename into symlinked read-only output dir = %s, want EXDEV", errno)
	}

	// 3. Relative link to restricted child MUST fail with EACCES.
	if _, errno := parentHandle.Open(ctx, pythonruntime.OpenRequest{Path: "rel_restricted.txt", Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read restricted child via parent link = %s, want EACCES", errno)
	}

	// 4. Relative link to shared .tmp MUST fail with EACCES (and via folding alias).
	if _, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, "rel_tmp.txt")), Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read shared .tmp via relative link = %s, want EACCES", errno)
	}
	if _, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, ".TMP", "scratch.tmp")), Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("read shared .tmp via folded alias = %s, want EACCES", errno)
	}

	// 5. Admitted sibling link succeeds and records sibling root/branch evidence!
	fSib, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: filepath.ToSlash(filepath.Join(parentDir, "abs_sib.txt")), Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("read admitted sibling link = %s, want success", errno)
	}
	if got := string(readAllGuest(t, fSib)); got != "FROM_SIBLING" {
		t.Fatalf("sibling link content = %q, want FROM_SIBLING", got)
	}
	_ = fSib.Close()

	// Verify zero staged writes and correct sibling root/branch in document read evidence.
	if len(ev.OverlayEvents()) != 0 {
		t.Fatalf("expected 0 staged overlay mutations after refused writes, got %+v", ev.OverlayEvents())
	}
	var sawSiblingRead bool
	for _, r := range ev.DocumentReads() {
		if r.Target.RootID == "sibling" && r.Target.Branch == "sib-br" && r.Target.RelPath == "shared.txt" {
			sawSiblingRead = true
		}
	}
	if !sawSiblingRead {
		t.Fatalf("expected sibling root/branch document read witness, got %+v", ev.DocumentReads())
	}
}
