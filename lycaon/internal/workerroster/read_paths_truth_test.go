package workerroster_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/layeredfs"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The roster must report files a worker actually read, never files only
// recorded as write touches or write evidence.
func TestRosterReadPathsReportRealReadsNotWriteTouches(t *testing.T) {
	f := newFixture(t)
	sessions := sessionstore.NewSQL(f.db)
	f.source.ReadPaths = sessions.Evidence.ReadPaths

	writeTouches := workerworkspace.NewTouchLedger()

	w := f.worker(t, "writer", "implementer")
	f.admit(t, w, "job-w1", api.WorkerStatusRunning)

	// Record a write touch (what BeforeWorkerWrite records) for a file never read.
	writeTouches.RecordTouch("job-w1", layeredfs.QualifiedPath{Rel: "src/about_to_change.go"}, nil, "")

	// Record a real read observation and a write mutation observation in the worker's child session.
	testutil.FailErr(t, "record read evidence", sessions.Evidence.UpsertEvidenceRecord(t.Context(), "child-writer", evidence.Record{
		Handle: "read#1",
		Kind:   evidence.SourceDeliveryKind,
		Shape:  evidence.ShapeFileRegion,
		Path:   "src/actually_read.go",
	}))
	testutil.FailErr(t, "record write evidence", sessions.Evidence.UpsertEvidenceRecord(t.Context(), "child-writer", evidence.Record{
		Handle: "write#1",
		Kind:   "write",
		Shape:  evidence.ShapeFileRegion,
		Path:   "src/only_written.go",
	}))

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "Build", err)
	if len(roster.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(roster.Rows))
	}
	readPaths := roster.Rows[0].Read.Shown
	if slices.Contains(readPaths, "src/about_to_change.go") {
		t.Errorf("read paths falsely include write touch: %v", readPaths)
	}
	if slices.Contains(readPaths, "src/only_written.go") {
		t.Errorf("read paths falsely include write evidence: %v", readPaths)
	}
	if !slices.Contains(readPaths, "src/actually_read.go") {
		t.Errorf("read paths missing real read src/actually_read.go: %v", readPaths)
	}

	board, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "Board", err)
	if len(board) != 1 || !slices.Equal(board[0].ReadPaths, []string{"src/actually_read.go"}) {
		t.Fatalf("board read paths = %+v, want [src/actually_read.go]", board)
	}
}
