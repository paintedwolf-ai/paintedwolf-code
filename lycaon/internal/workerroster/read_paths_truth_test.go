package workerroster_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/layeredfs"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

func commitSourceRead(t *testing.T, sessions *sessionstore.Repositories, sessionID, path, tag string) {
	t.Helper()
	body := []byte("content of " + path + " (" + tag + ")\n")
	sum := sha256.Sum256(body)
	pin := toolcontract.SourcePin{
		SourceID:       "src:" + path,
		Revision:       "rev:" + tag,
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(body)),
	}
	mapping := toolcontract.StreamSourceMapping{
		Source:          pin,
		SourceStartByte: 0,
		SourceEndByte:   int64(len(body)),
		OutputEndByte:   int64(len(body)),
	}
	obs, err := evidence.ConfirmDeliveredSource(path, pin, body, body, mapping, "resp:"+tag, "deliv:"+tag)
	testutil.FailErr(t, "confirm source delivery", err)
	_, err = sessions.Evidence.CommitDeliveredSource(t.Context(), sessionID, obs)
	testutil.FailErr(t, "commit source delivery", err)
}

// The roster must report files a worker actually read (most recent first,
// bounded with omitted count), never files only recorded as write touches,
// write evidence, or secret-exposure markers.
func TestRosterReadPathsReportRealReadsNotWriteTouches(t *testing.T) {
	f := newFixture(t)
	sessions := sessionstore.NewSQL(f.db)
	sessions.SetDataDir(t.TempDir())
	f.source.ReadPaths = sessions.Evidence.ReadPaths

	writeTouches := workerworkspace.NewTouchLedger()

	w := f.worker(t, "writer", "implementer")
	f.admit(t, w, "job-w1", api.WorkerStatusRunning)

	// Record a write touch (what BeforeWorkerWrite records) for a file never read.
	writeTouches.RecordTouch("job-w1", layeredfs.QualifiedPath{Rel: "src/about_to_change.go"}, nil, "")

	// Record a real read observation, a write mutation observation, and a secret-exposure marker.
	commitSourceRead(t, sessions, "child-writer", "src/actually_read.go", "r1")
	testutil.FailErr(t, "record write evidence", sessions.Evidence.UpsertEvidenceRecord(t.Context(), "child-writer", evidence.Record{
		Handle: "write#1",
		Kind:   "write",
		Shape:  evidence.ShapeFileRegion,
		Path:   "src/only_written.go",
	}))
	testutil.FailErr(t, "record secret marker", sessions.Evidence.MarkSecretExposureOnRead(t.Context(), "child-writer", ".env"))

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
	if slices.Contains(readPaths, ".env") {
		t.Errorf("read paths falsely include secret-exposure marker: %v", readPaths)
	}
	if !slices.Equal(readPaths, []string{"src/actually_read.go"}) {
		t.Errorf("read paths = %v, want [src/actually_read.go]", readPaths)
	}

	board, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "Board", err)
	if len(board) != 1 || !slices.Equal(board[0].ReadPaths, []string{"src/actually_read.go"}) {
		t.Fatalf("board read paths = %+v, want [src/actually_read.go]", board)
	}
}

// A long-lived worker's roster row must show its most recently read files
// first, bounded to MaxPaths, with Omitted counting earlier distinct reads.
func TestRosterReadPathsShowMostRecentFirstWithOmittedCount(t *testing.T) {
	f := newFixture(t)
	sessions := sessionstore.NewSQL(f.db)
	sessions.SetDataDir(t.TempDir())
	f.source.ReadPaths = sessions.Evidence.ReadPaths

	w := f.worker(t, "reader", "repo-researcher")
	f.admit(t, w, "job-r1", api.WorkerStatusRunning)

	// Read 8 distinct files in order f0..f7, then re-read f1 so f1 becomes newest.
	for i := range 8 {
		path := fmt.Sprintf("src/f%d.go", i)
		commitSourceRead(t, sessions, "child-reader", path, fmt.Sprintf("first-%d", i))
	}
	commitSourceRead(t, sessions, "child-reader", "src/f1.go", "reread-1")

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "Build", err)
	if len(roster.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(roster.Rows))
	}
	wantShown := []string{
		"src/f1.go",
		"src/f7.go",
		"src/f6.go",
		"src/f5.go",
		"src/f4.go",
		"src/f3.go",
	}
	if len(wantShown) != workerroster.MaxPaths {
		t.Fatalf("test assumption: MaxPaths = %d, want %d", workerroster.MaxPaths, len(wantShown))
	}
	if got := roster.Rows[0].Read.Shown; !slices.Equal(got, wantShown) {
		t.Fatalf("Read.Shown = %v, want %v", got, wantShown)
	}
	if got := roster.Rows[0].Read.Omitted; got != 2 {
		t.Fatalf("Read.Omitted = %d, want 2", got)
	}

	board, err := f.source.Board(t.Context(), "coord")
	testutil.FailErr(t, "Board", err)
	if len(board) != 1 || !slices.Equal(board[0].ReadPaths, wantShown) || board[0].ReadOmitted != 2 {
		t.Fatalf("board read = (%v, omitted=%d), want (%v, omitted=2)", board[0].ReadPaths, board[0].ReadOmitted, wantShown)
	}
}
