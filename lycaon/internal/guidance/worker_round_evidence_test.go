package guidance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMergeWorkerRoundEvidenceInvalidatesMovedLinesAndErrorsOnUnreadableRoot(t *testing.T) {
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
	merged, err := MergeWorkerRoundEvidence(roots, evidence.Ledger{}, session)
	testutil.FailErr(t, "merge unchanged", err)
	if _, ok := merged.Handles["read#1"]; !ok {
		t.Fatal("expected unchanged file observation to remain valid")
	}

	// Inserting a single line above moves func target() from line 3 to line 4;
	// the earlier line-pinned observation must no longer count as valid.
	testutil.FailErr(t, "insert line above", os.WriteFile(path, []byte("// added\npackage sample\n\nfunc target() {}\n"), 0o644))
	merged, err = MergeWorkerRoundEvidence(roots, evidence.Ledger{}, session)
	testutil.FailErr(t, "merge after line shift", err)
	if _, ok := merged.Handles["read#1"]; ok {
		t.Fatal("expected earlier observation with shifted line numbers to be invalidated")
	}

	// A root that cannot be opened returns an error instead of counting the file as unchanged.
	missingRoot := filepath.Join(dir, "does-not-exist")
	if _, err := MergeWorkerRoundEvidence(evidence.CitationRoots{ProjectDir: missingRoot}, evidence.Ledger{}, session); err == nil {
		t.Fatal("expected error when workspace root cannot be opened")
	}

	// No roots at all also returns an error for a file observation.
	if _, err := MergeWorkerRoundEvidence(evidence.CitationRoots{}, evidence.Ledger{}, session); err == nil {
		t.Fatal("expected error when no workspace roots are available")
	}
}
