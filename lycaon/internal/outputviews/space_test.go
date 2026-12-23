package outputviews_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

const spaceBody = 1 << 10

func (f *outputViewFixture) publishResult(t *testing.T, mgr *outputviews.Manager, n int) (outputviews.View, string) {
	t.Helper()
	body := strings.Repeat(string(rune('a'+n)), spaceBody)
	rel, sha := f.putRetainedBlob(t, body)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID: f.sessionID, ProjectID: f.projectID, OccurrenceKey: fmt.Sprintf("result-%d", n),
		ToolName: "command", ToolCallID: fmt.Sprintf("call-%d", n), BlobRelPath: rel, BlobSHA256: sha, Representation: "text",
		Complete: true, RetainedBytes: spaceBody, OriginalBytes: spaceBody, Origin: "tool_result", OutputDir: f.outputDir,
	})
	testutil.FailErr(t, "publish result", err)
	return view, body
}

func (f *outputViewFixture) bytesOnDisk(t *testing.T) int64 {
	t.Helper()
	var total int64
	testutil.FailErr(t, "walk output", filepath.WalkDir(f.outputDir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			total += info.Size()
		}
		return err
	}))
	return total
}

func (f *outputViewFixture) endedJob(handle string, size int) bgprocess.LiveEndedRetention {
	return bgprocess.LiveEndedRetention{
		SessionID: f.sessionID, ProjectID: f.projectID, Subdir: scratch.JobOutputsSubdir, HostID: handle, OutputDir: f.outputDir,
		Files: []bgprocess.LiveEndedFile{{Leaf: "output.txt", Representation: "text", Content: []byte(strings.Repeat("j", size)), Complete: true}},
	}
}

// However many results a session makes, each gets its file and each stays
// readable, while the folder never outgrows its limit.
func TestEveryResultStaysReadableWithinTheLimit(t *testing.T) {
	const limit = 4 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit)
	views := make([]outputviews.View, 9)
	bodies := make([]string, len(views))
	for i := range views {
		views[i], bodies[i] = f.publishResult(t, mgr, i)
		assertDiskFileBytes(t, f.outputDir, views[i].RelPath, []byte(bodies[i]))
		if got := f.bytesOnDisk(t); got > limit {
			t.Fatalf("%d bytes after result %d, limit %d", got, i, limit)
		}
	}
	for i := range views {
		testutil.FailErr(t, "read again", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, views[i].RelPath))
		assertDiskFileBytes(t, f.outputDir, views[i].RelPath, []byte(bodies[i]))
		if got := f.bytesOnDisk(t); got > limit {
			t.Fatalf("%d bytes after reading result %d, limit %d", got, i, limit)
		}
	}
}

// While files are held, all are there, new ones included; afterwards the
// folder returns to its limit.
func TestHeldFilesAreCompleteUntilReleased(t *testing.T) {
	const limit = 4 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit)
	for i := range 6 {
		f.publishResult(t, mgr, i)
	}
	first, err := mgr.HoldSessionFiles(t.Context(), f.sessionID, f.outputDir)
	testutil.FailErr(t, "hold", err)
	second, err := mgr.HoldSessionFiles(t.Context(), f.sessionID, f.outputDir)
	testutil.FailErr(t, "hold twice", err)
	f.publishResult(t, mgr, 6)
	first()
	first()
	if got := f.bytesOnDisk(t); got != 7*spaceBody {
		t.Fatalf("%d bytes while held, want all 7 results", got)
	}
	second()
	if got := f.bytesOnDisk(t); got != limit {
		t.Fatalf("%d bytes after release, want %d", got, limit)
	}
}

// A file that is gone together with its stored copy is reported with the call
// that made it, and the other files are held all the same.
func TestLostFileNamesItsCall(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, 4*spaceBody)
	lost, _ := f.publishResult(t, mgr, 0)
	kept, body := f.publishResult(t, mgr, 1)
	_, blob := lookupViewRow(t, f, lost.RelPath)
	testutil.FailErr(t, "remove stored copy", os.Remove(tooloutput.DiskPath(project.HostDataDir(f.dataDir, f.projectID), blob)))
	for _, view := range []outputviews.View{lost, kept} {
		testutil.FailErr(t, "remove file", os.Remove(filepath.Join(f.outputDir, filepath.FromSlash(view.RelPath))))
	}
	release, err := mgr.HoldSessionFiles(t.Context(), f.sessionID, f.outputDir)
	defer release()
	var gone *outputviews.LostOutputError
	if !errors.As(err, &gone) || gone.ToolName != "command" || gone.ToolCallID != "call-0" {
		t.Fatalf("hold = %v, want the lost result of call-0", err)
	}
	assertDiskFileBytes(t, f.outputDir, kept.RelPath, []byte(body))
}

// Running jobs share their part of the folder. A job that used its grant to
// the last byte keeps its final files, and results still fit beside it.
func TestRunningJobsLeaveRoomForResults(t *testing.T) {
	const limit = 4 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit)
	first, err := mgr.ReserveLive(t.Context(), f.sessionID, "job-1", f.outputDir, spaceBody)
	testutil.FailErr(t, "reserve", err)
	second, err := mgr.ReserveLive(t.Context(), f.sessionID, "job-2", f.outputDir, 10*limit)
	testutil.FailErr(t, "reserve the rest", err)
	if first != spaceBody || second <= 0 || first+second >= limit {
		t.Fatalf("grants %d and %d of %d", first, second, limit)
	}
	view, body := f.publishResult(t, mgr, 0)
	assertDiskFileBytes(t, f.outputDir, view.RelPath, []byte(body))

	testutil.FailErr(t, "retain a job that filled its grant", mgr.RetainLiveEnded(t.Context(), f.endedJob("job-2", int(second))))
	testutil.FailErr(t, "read its output", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, "jobs/job-2/output.txt"))
	if got := f.bytesOnDisk(t); got+first > limit {
		t.Fatalf("%d bytes on disk beside %d reserved, limit %d", got, first, limit)
	}
}

// A job that ends while others reserve is counted once and never not at all.
func TestReserveWhileJobsEndNeverOverbooks(t *testing.T) {
	const limit = 8 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit)
	for round := range 10 {
		ending, next := fmt.Sprintf("job-%d", round), fmt.Sprintf("job-%d", round+1)
		held, err := mgr.ReserveLive(t.Context(), f.sessionID, ending, f.outputDir, 2*spaceBody)
		testutil.FailErr(t, "reserve", err)
		retained := make(chan error, 1)
		go func() { retained <- mgr.RetainLiveEnded(t.Context(), f.endedJob(ending, int(held))) }()
		grant, err := mgr.ReserveLive(t.Context(), f.sessionID, next, f.outputDir, limit)
		testutil.FailErr(t, "reserve beside an ending job", err)
		testutil.FailErr(t, "retain", <-retained)
		var present int64
		testutil.FailErr(t, "sum present files", f.sqlDB.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(retained_bytes), 0) FROM session_output_views WHERE session_id = ? AND placement = 'present'`, f.sessionID).Scan(&present))
		if present+grant > limit {
			t.Fatalf("round %d: %d bytes of files beside a grant of %d, limit %d", round, present, grant, limit)
		}
		mgr.SettleLive(f.sessionID, next, 0)
	}
}

func TestUnreadableStoreIsNotAnEmptyFolder(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, 4*spaceBody)
	_, err := f.sqlDB.ExecContext(t.Context(), `ALTER TABLE session_output_views RENAME TO unreadable_views`)
	testutil.FailErr(t, "make the store unreadable", err)
	if grant, err := mgr.ReserveLive(t.Context(), f.sessionID, "job", f.outputDir, spaceBody); err == nil {
		t.Fatalf("granted %d bytes without knowing what the folder holds", grant)
	}
}

// Whatever a crash left of a job's status, its files get rows and an ended
// status that does not claim a time, once.
func TestInterruptedJobKeepsWhatItWrote(t *testing.T) {
	live, err := json.Marshal(bgprocess.LiveOutputStatus{SchemaVersion: 1, Kind: "job", Handle: "job", Generation: 4, State: "live", Running: true})
	testutil.FailErr(t, "encode live status", err)
	for name, status := range map[string]string{"live status": string(live), "cut status": `{"schema_`, "no status": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
			for leaf, content := range map[string]string{"output.txt": "partial\n", "status.json": status} {
				if content != "" {
					testutil.FailErr(t, "seed "+leaf, scratch.PublishLiveOutputFile(f.outputDir, scratch.LiveOutputFile{Subdir: scratch.JobOutputsSubdir, HostID: "job", Leaf: leaf}, strings.NewReader(content)))
				}
			}
			var after []byte
			for range 2 {
				testutil.FailErr(t, "recover", mgr.RecoverInterruptedLiveViews(t.Context(), f.sessionID, f.outputDir))
				raw, err := os.ReadFile(filepath.Join(f.outputDir, "jobs", "job", "status.json"))
				testutil.FailErr(t, "read status", err)
				got, ok := bgprocess.ParseLiveOutputStatus(raw)
				if !ok || got.State != "ended" || got.Running || !got.Interrupted || got.FinishedAt != "" || got.Files["output.txt"].Bytes != 8 || got.Files["output.txt"].Complete {
					t.Fatalf("status = %+v", got)
				}
				if after != nil && string(raw) != string(after) {
					t.Fatalf("a second recovery changed the status:\n%s\n%s", after, raw)
				}
				after = raw
			}
			testutil.FailErr(t, "lose the file", os.Remove(filepath.Join(f.outputDir, "jobs", "job", "output.txt")))
			testutil.FailErr(t, "bring it back", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, "jobs/job/output.txt"))
			assertDiskFileBytes(t, f.outputDir, "jobs/job/output.txt", []byte("partial\n"))
		})
	}
}
