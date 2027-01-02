package guidance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMergeWorkerRoundEvidenceInvalidatesMovedLinesAndTracksUnavailable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.go")
	testutil.FailErr(t, "write initial", os.WriteFile(path, []byte("package sample\n\nfunc target() {}\n"), 0o644))

	rec := evidence.Record{
		Handle: "read#1",
		Kind:   "read",
		Shape:  evidence.ShapeFileRegion,
		Path:   "sample.go",
		Body:   []string{"3: func target() {}"},
	}
	session := evidence.AssembleLedger([]evidence.Record{rec})
	roots := evidence.CitationRoots{ProjectDir: dir}

	// Unchanged file keeps the earlier record.
	merged, unavailable := MergeWorkerRoundEvidence(roots, evidence.Ledger{}, session)
	if len(unavailable) != 0 {
		t.Fatalf("unexpected unavailable observations: %+v", unavailable)
	}
	if _, ok := merged.Handles["read#1"]; !ok {
		t.Fatal("expected unchanged file observation to remain valid")
	}

	// Inserting a single line above moves func target() from line 3 to line 4;
	// the earlier line-pinned observation must no longer count as valid.
	testutil.FailErr(t, "insert line above", os.WriteFile(path, []byte("// added\npackage sample\n\nfunc target() {}\n"), 0o644))
	merged, unavailable = MergeWorkerRoundEvidence(roots, evidence.Ledger{}, session)
	if len(unavailable) != 0 {
		t.Fatalf("unexpected unavailable observations after line shift: %+v", unavailable)
	}
	if _, ok := merged.Handles["read#1"]; ok {
		t.Fatal("expected earlier observation with shifted line numbers to be invalidated")
	}

	// A root that cannot be opened leaves the merged ledger and records why instead of erroring.
	missingRoot := filepath.Join(dir, "does-not-exist")
	merged, unavailable = MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: missingRoot}, evidence.Ledger{}, session)
	if _, ok := merged.Handles["read#1"]; ok {
		t.Fatal("expected unopenable root observation to leave merged ledger")
	}
	if len(unavailable) != 1 || unavailable[0].Gone || !strings.Contains(unavailable[0].Reason, "folder could not be opened") {
		t.Fatalf("unavailable = %+v, want uncheckable folder-open reason", unavailable)
	}
}

func TestMergeWorkerRoundEvidenceClassifiesUncheckableAndGoneEvents(t *testing.T) {
	t.Run("grown beyond maxTreeVerifyBytes", func(t *testing.T) {
		prevMax := maxTreeVerifyBytes
		t.Cleanup(func() { maxTreeVerifyBytes = prevMax })
		maxTreeVerifyBytes = 64

		dir := t.TempDir()
		testutil.FailErr(t, "write oversized", os.WriteFile(filepath.Join(dir, "big.go"), []byte(strings.Repeat("x", 128)), 0o600))
		session := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "big.go", Body: []string{"1: small"}}})

		merged, unavailable := MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: dir}, evidence.Ledger{}, session)
		if _, ok := merged.Handles["read#1"]; ok {
			t.Fatal("oversized file should leave merged ledger")
		}
		if len(unavailable) != 1 || unavailable[0].Gone || !strings.Contains(unavailable[0].Reason, "size limit") {
			t.Fatalf("unavailable = %+v, want size-limit uncheckable", unavailable)
		}
	})

	t.Run("replaced by directory", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(dir, "entry.go"), 0o755))
		session := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "entry.go", Body: []string{"1: package p"}}})

		merged, unavailable := MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: dir}, evidence.Ledger{}, session)
		if _, ok := merged.Handles["read#1"]; ok {
			t.Fatal("directory-replaced file should leave merged ledger")
		}
		if len(unavailable) != 1 || unavailable[0].Gone || !strings.Contains(unavailable[0].Reason, "directory") {
			t.Fatalf("unavailable = %+v, want directory uncheckable", unavailable)
		}
	})

	t.Run("removed scratch subfolder is gone", func(t *testing.T) {
		scratchDir := t.TempDir()
		session := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "@scratch/sub/note.txt", Body: []string{"1: hi"}}})
		session.SetOwnWrites(nil, projectroot.SessionAreas{Scratch: scratchDir})

		merged, unavailable := MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: t.TempDir()}, evidence.Ledger{}, session)
		if _, ok := merged.Handles["read#1"]; ok {
			t.Fatal("removed scratch subfolder file should leave merged ledger")
		}
		if len(unavailable) != 1 || !unavailable[0].Gone {
			t.Fatalf("unavailable = %+v, want Gone=true", unavailable)
		}
	})

	t.Run("parent folder replaced by file is gone", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write parent file", os.WriteFile(filepath.Join(dir, "parent"), []byte("not a dir"), 0o600))
		session := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "parent/child.go", Body: []string{"1: package p"}}})

		merged, unavailable := MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: dir}, evidence.Ledger{}, session)
		if _, ok := merged.Handles["read#1"]; ok {
			t.Fatal("ENOTDIR file should leave merged ledger")
		}
		if len(unavailable) != 1 || !unavailable[0].Gone {
			t.Fatalf("unavailable = %+v, want Gone=true", unavailable)
		}
	})

	t.Run("detached project folder is uncheckable", func(t *testing.T) {
		activeDir := t.TempDir()
		session := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "@detached/file.go", Body: []string{"1: package p"}}})
		roots := evidence.CitationRoots{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "app", Path: activeDir}},
			ActiveRootID: "r1",
		}

		merged, unavailable := MergeWorkerRoundEvidence(roots, evidence.Ledger{}, session)
		if _, ok := merged.Handles["read#1"]; ok {
			t.Fatal("detached root file should leave merged ledger")
		}
		if len(unavailable) != 1 || unavailable[0].Gone || !strings.Contains(unavailable[0].Reason, "no longer attached") {
			t.Fatalf("unavailable = %+v, want detached-folder uncheckable", unavailable)
		}
	})
}
