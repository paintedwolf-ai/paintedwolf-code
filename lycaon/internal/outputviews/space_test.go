package outputviews_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

const spaceBody = 1 << 10

func (f *outputViewFixture) publishResult(t *testing.T, mgr *outputviews.Manager, n int) (outputviews.View, string) {
	t.Helper()
	body := strings.Repeat(string(rune('a'+n)), spaceBody)
	rel, sha := f.putRetainedBlob(t, body)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID: f.sessionID, ProjectID: f.projectID, OccurrenceKey: fmt.Sprintf("result-%d", n),
		ToolName: "fetch_url", BlobRelPath: rel, BlobSHA256: sha, Representation: "text",
		Complete: true, RetainedBytes: spaceBody, OriginalBytes: spaceBody, Origin: "tool_result", OutputDir: f.outputDir,
	})
	testutil.FailErr(t, "publish result", err)
	return view, body
}

// nextStep appends a model step that calls a tool.
func (f *outputViewFixture) nextStep(t *testing.T, sessionID string) {
	t.Helper()
	testutil.FailErr(t, "append model step", f.sessions.Transcript.AppendMessages(t.Context(), sessionID, api.Message{
		Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "true"}}},
	}))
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

// However many results a session makes, each gets its file, the newest stay,
// and the ones given up say so.
func TestNewResultsReplaceTheOldest(t *testing.T) {
	const fits = 4
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, fits*spaceBody, f.sessions)
	var kept []int
	views := map[int]outputviews.View{}
	for _, n := range []int{0, 1, 2, 3, 4, 1, 5, 6, 0, 7, 8, 7, 9} {
		f.nextStep(t, f.sessionID)
		view, body := f.publishResult(t, mgr, n)
		views[n] = view
		assertDiskFileBytes(t, f.outputDir, view.RelPath, []byte(body))
		kept = append(slices.DeleteFunc(kept, func(old int) bool { return old == n }), n)
		kept = kept[max(0, len(kept)-fits):]
		for seen, view := range views {
			err := mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath)
			var gone *outputviews.GoneOutputError
			switch {
			case slices.Contains(kept, seen):
				testutil.FailErr(t, fmt.Sprintf("read result %d after %d", seen, n), err)
			case !errors.As(err, &gone) || !gone.Released || gone.Live || gone.ToolName != "fetch_url":
				t.Fatalf("read of result %d, given up before %d, = %v", seen, n, err)
			default:
				assertDiskFileAbsent(t, f.outputDir, view.RelPath)
			}
		}
		if got := f.bytesOnDisk(t); got != int64(len(kept))*spaceBody {
			t.Fatalf("%d bytes on disk after result %d, want %d results", got, n, len(kept))
		}
		removed, err := mgr.CountReleased(t.Context(), f.sessionID, []string{"results"})
		testutil.FailErr(t, "count", err)
		if removed != len(views)-len(kept) {
			t.Fatalf("%d files counted as removed after result %d, want %d", removed, n, len(views)-len(kept))
		}
	}
	for folder, want := range map[string]int{"": len(views) - fits, "jobs": 0, filepath.Dir(views[2].RelPath): 1, filepath.Dir(views[9].RelPath): 0} {
		if got, err := mgr.CountReleased(t.Context(), f.sessionID, []string{folder}); err != nil || got != want {
			t.Fatalf("removed files under %q = %d, %v; want %d", folder, got, err, want)
		}
	}
}

// nameInMessage appends a tool message that names a stored text.
func (f *outputViewFixture) nameInMessage(t *testing.T, sessionID, rel string) {
	t.Helper()
	testutil.FailErr(t, "append message", f.sessions.Transcript.AppendMessages(t.Context(), sessionID, api.Message{
		Role: api.MessageRoleTool, Content: "full output: " + rel, ToolResult: &api.ToolResult{Content: rel, Outcome: api.ToolResultOutcomeCompleted},
	}))
}

// A text that a message names stays readable and keeps its room. When such
// texts fill the space, a new one is refused and nothing is given up for it.
func TestNamedTextsKeepTheirRoom(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, 2*spaceBody, f.sessions)
	named, _ := f.publishResult(t, mgr, 0)
	f.nameInMessage(t, f.sessionID, named.BlobRelPath)
	other, _ := f.publishResult(t, mgr, 1)
	f.nextStep(t, f.sessionID)
	f.nextStep(t, f.sessionID)
	last, _ := f.publishResult(t, mgr, 2)
	testutil.FailErr(t, "read the named result", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, named.RelPath))
	assertDiskFileAbsent(t, f.outputDir, other.RelPath)

	f.nameInMessage(t, f.sessionID, last.BlobRelPath)
	body := "refused"
	rel, sha := f.putRetainedBlob(t, body)
	_, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID: f.sessionID, ProjectID: f.projectID, OccurrenceKey: "refused", BlobRelPath: rel, BlobSHA256: sha, Representation: "text",
		Complete: true, RetainedBytes: int64(len(body)), OriginalBytes: int64(len(body)), OutputDir: f.outputDir,
	})
	if !errors.Is(err, outputviews.ErrSpaceInUse) || errors.Is(err, outputviews.ErrQuotaExceeded) {
		t.Fatalf("publish beside named texts = %v, want ErrSpaceInUse", err)
	}
	for _, view := range []outputviews.View{named, last} {
		testutil.FailErr(t, "read after the refusal", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath))
	}
}

// What a step returned is still there for a call of the next step, whatever else
// wants its room meanwhile: results of the same step, a growing job, and the
// output of the next step itself. The step after that may take it.
func TestResultStaysForTheNextStep(t *testing.T) {
	const limit = 4 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit, f.sessions)
	f.nextStep(t, f.sessionID)
	named, _ := f.publishResult(t, mgr, 0)
	f.nameInMessage(t, f.sessionID, named.BlobRelPath)
	old, _ := f.publishResult(t, mgr, 1)
	f.nextStep(t, f.sessionID)

	f.nextStep(t, f.sessionID)
	made, body := f.publishResult(t, mgr, 2)
	f.publishResult(t, mgr, 3)
	assertStays := func(when string) {
		t.Helper()
		testutil.FailErr(t, "read "+when, mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, made.RelPath))
		assertDiskFileBytes(t, f.outputDir, made.RelPath, []byte(body))
	}
	grant, err := mgr.ReserveLive(t.Context(), f.sessionID, "job", f.outputDir, 10*limit)
	testutil.FailErr(t, "grow a job", err)
	assertDiskFileAbsent(t, f.outputDir, old.RelPath)
	if grant != spaceBody {
		t.Fatalf("job got %d bytes, want what is left beside the results in use, %d", grant, spaceBody)
	}
	assertStays("beside a growing job")

	f.nextStep(t, f.sessionID)
	refused := strings.Repeat("r", spaceBody)
	rel, sha := f.putRetainedBlob(t, refused)
	_, err = mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID: f.sessionID, ProjectID: f.projectID, OccurrenceKey: "next", BlobRelPath: rel, BlobSHA256: sha, Representation: "text",
		Complete: true, RetainedBytes: spaceBody, OriginalBytes: spaceBody, OutputDir: f.outputDir,
	})
	if !errors.Is(err, outputviews.ErrSpaceInUse) {
		t.Fatalf("publish into a space in use = %v, want ErrSpaceInUse", err)
	}
	assertStays("in the next step")

	f.nextStep(t, f.sessionID)
	f.publishResult(t, mgr, 4)
	assertDiskFileAbsent(t, f.outputDir, made.RelPath)
}

// A stop after the release was committed leaves neither file nor text.
func TestInterruptedReleaseIsFinishedAtStartup(t *testing.T) {
	f := newFixture(t)
	view, _ := f.publishResult(t, outputviews.New(f.sqlDB, f.dataDir, 4*spaceBody, f.sessions), 0)
	f.ageStoredTexts(t)
	_, err := f.sqlDB.ExecContext(t.Context(), `UPDATE session_output_views SET state = 'releasing', retained_bytes = 0 WHERE host_id = ?`, view.HostID)
	testutil.FailErr(t, "stop after the commit", err)
	restarted := outputviews.New(f.sqlDB, f.dataDir, 4*spaceBody, f.sessions)
	testutil.FailErr(t, "recover", restarted.RecoverUnfinished(t.Context(), func(context.Context, string) (string, error) { return f.outputDir, nil }))
	assertDiskFileAbsent(t, f.outputDir, view.RelPath)
	if left := f.storedTexts(t); len(left) != 0 {
		t.Fatalf("released texts still stored: %v", left)
	}
	var gone *outputviews.GoneOutputError
	if err := restarted.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath); !errors.As(err, &gone) || !gone.Released {
		t.Fatalf("read after recovery = %v, want released", err)
	}
}

type stoppingReclaimer struct {
	store outputviews.TextReclaimer
	after bool
}

var errStopped = errors.New("process stopped")

func (r stoppingReclaimer) ReclaimSpills(ctx context.Context, projectID string, relPaths ...string) {
	if r.after {
		r.store.ReclaimSpills(ctx, projectID, relPaths...)
	}
	panic(errStopped)
}

// A stop right before or right after the text goes is finished by the next
// start alone, without a later release or a session read.
func TestStopWhileReclaimingIsFinishedAtStartup(t *testing.T) {
	for name, after := range map[string]bool{"before the text goes": false, "after the text went": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			stopping := outputviews.New(f.sqlDB, f.dataDir, spaceBody, stoppingReclaimer{store: f.sessions, after: after})
			old, _ := f.publishResult(t, stopping, 0)
			f.ageStoredTexts(t)
			f.nextStep(t, f.sessionID)
			f.nextStep(t, f.sessionID)
			func() {
				defer func() {
					if stopped := recover(); stopped != errStopped {
						t.Fatalf("publish stopped with %v, want the stop while reclaiming", stopped)
					}
				}()
				f.publishResult(t, stopping, 1)
			}()
			assertDiskFileAbsent(t, f.outputDir, old.RelPath)
			restarted := outputviews.New(f.sqlDB, f.dataDir, spaceBody, f.sessions)
			testutil.FailErr(t, "recover", restarted.RecoverUnfinished(t.Context(), func(context.Context, string) (string, error) { return f.outputDir, nil }))
			if stored, named := f.storedTexts(t), f.namedTexts(t); len(named) != 1 || !slices.Equal(stored, named) {
				t.Fatalf("after the restart: stored %v, named %v", stored, named)
			}
			var gone *outputviews.GoneOutputError
			if err := restarted.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, old.RelPath); !errors.As(err, &gone) || !gone.Released {
				t.Fatalf("read after the restart = %v, want released", err)
			}
		})
	}
}

func (f *outputViewFixture) storedTexts(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(project.HostDataDir(f.dataDir, f.projectID), tooloutput.ToolOutputSpillDir))
	if !errors.Is(err, fs.ErrNotExist) {
		testutil.FailErr(t, "list stored texts", err)
	}
	texts := make([]string, 0, len(entries))
	for _, entry := range entries {
		texts = append(texts, tooloutput.ToolOutputSpillDir+"/"+entry.Name())
	}
	slices.Sort(texts)
	return texts
}

// ageStoredTexts puts every stored text past the time in which a text that
// nothing names yet is left alone.
func (f *outputViewFixture) ageStoredTexts(t *testing.T) {
	t.Helper()
	settled := time.Now().Add(-time.Hour)
	for _, rel := range f.storedTexts(t) {
		testutil.FailErr(t, "age "+rel, os.Chtimes(tooloutput.DiskPath(project.HostDataDir(f.dataDir, f.projectID), rel), settled, settled))
	}
}

func (f *outputViewFixture) namedTexts(t *testing.T) []string {
	t.Helper()
	rows, err := f.sqlDB.QueryContext(t.Context(), `
		SELECT blob_rel_path FROM session_output_views WHERE state IN ('pending', 'present')
		UNION SELECT rel_path FROM message_spill_refs
		UNION SELECT rel_path FROM compaction_spill_refs`)
	testutil.FailErr(t, "list named texts", err)
	defer func() { _ = rows.Close() }()
	named := []string{}
	for rows.Next() {
		var rel string
		testutil.FailErr(t, "scan named text", rows.Scan(&rel))
		named = append(named, rel)
	}
	testutil.FailErr(t, "read named texts", rows.Err())
	slices.Sort(named)
	return named
}

// After any order of keeping, releasing, compacting and deleting, the disk
// holds exactly the texts that a session file, a message or a compaction names.
func TestStoredTextsAreExactlyTheNamedOnes(t *testing.T) {
	const limit = 3 * spaceBody
	for seed := range uint64(6) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			f := newFixture(t)
			mgr := outputviews.New(f.sqlDB, f.dataDir, limit, f.sessions)
			random := rand.New(rand.NewPCG(seed, 0))
			sessions := []string{f.sessionID}
			compacted := map[string]int{}
			for step := range 60 {
				f.ageStoredTexts(t)
				which := random.IntN(len(sessions))
				session := sessions[which]
				f.nextStep(t, session)
				dirs, err := f.folders.Ensure(session)
				testutil.FailErr(t, "session folders", err)
				body := strings.Repeat(string(rune('a'+random.IntN(12))), spaceBody)
				rel, sha := f.putRetainedBlob(t, body)
				action := "keep"
				switch pick := random.IntN(12); {
				case pick < 6:
					_, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
						SessionID: session, ProjectID: f.projectID, OccurrenceKey: fmt.Sprintf("step-%d", step), ToolName: "fetch_url",
						BlobRelPath: rel, BlobSHA256: sha, Representation: "text", Complete: true,
						RetainedBytes: spaceBody, OriginalBytes: spaceBody, Origin: "tool_result", OutputDir: dirs.Output,
					})
					if errors.Is(err, outputviews.ErrSpaceInUse) {
						// The reply then names the stored text itself.
						f.nameInMessage(t, session, rel)
						err = nil
					}
					testutil.FailErr(t, "keep", err)
				case pick < 8:
					action = "end a job"
					err := mgr.RetainLiveEnded(t.Context(), bgprocess.LiveEndedRetention{
						SessionID: session, ProjectID: f.projectID, Subdir: scratch.JobOutputsSubdir, HostID: fmt.Sprintf("job-%d", random.IntN(2)), OutputDir: dirs.Output,
						Files: []bgprocess.LiveEndedFile{{Leaf: "output.txt", Representation: "text", Content: []byte(body), Complete: true}},
					})
					if errors.Is(err, outputviews.ErrSpaceInUse) {
						f.nameInMessage(t, session, rel)
						err = nil
					}
					testutil.FailErr(t, "end a job", err)
				case pick < 9:
					action = "name in a message"
					f.nameInMessage(t, session, rel)
				case pick < 11:
					action = "compact"
					compacted[session]++
					testutil.FailErr(t, "compact", f.sessions.Compaction.PutCompactionView(t.Context(), session, store.CompactionView{
						Generation: compacted[session], Messages: []api.Message{{Role: api.MessageRoleTool, Content: rel, ToolResult: &api.ToolResult{Content: rel}}},
					}))
				default:
					action = "delete and start anew"
					testutil.FailErr(t, "delete session", f.sessions.Sessions.Delete(t.Context(), session))
					testutil.FailErr(t, "remove folders", f.folders.Remove(session))
					fresh, err := f.sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{ProjectID: f.projectID}, f.projectID)
					testutil.FailErr(t, "create session", err)
					sessions[which] = fresh.ID
					f.nameInMessage(t, fresh.ID, rel)
					if len(sessions) < 2 {
						second, err := f.sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{ProjectID: f.projectID}, f.projectID)
						testutil.FailErr(t, "create second session", err)
						sessions = append(sessions, second.ID)
					}
				}
				if stored, named := f.storedTexts(t), f.namedTexts(t); !slices.Equal(stored, named) {
					t.Fatalf("after step %d (%s): stored %v, named %v", step, action, stored, named)
				}
			}
		})
	}
}

// Running jobs share their part of the folder. A job that used its grant to
// the last byte keeps its final files, and results still fit beside it.
func TestRunningJobsLeaveRoomForResults(t *testing.T) {
	const limit = 4 * spaceBody
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit, nil)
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
	mgr := outputviews.New(f.sqlDB, f.dataDir, limit, nil)
	for round := range 10 {
		f.nextStep(t, f.sessionID)
		f.nextStep(t, f.sessionID)
		ending, next := fmt.Sprintf("job-%d", round), fmt.Sprintf("job-%d", round+1)
		held, err := mgr.ReserveLive(t.Context(), f.sessionID, ending, f.outputDir, 2*spaceBody)
		testutil.FailErr(t, "reserve", err)
		retained := make(chan error, 1)
		go func() { retained <- mgr.RetainLiveEnded(t.Context(), f.endedJob(ending, int(held))) }()
		grant, err := mgr.ReserveLive(t.Context(), f.sessionID, next, f.outputDir, limit)
		testutil.FailErr(t, "reserve beside an ending job", err)
		testutil.FailErr(t, "retain", <-retained)
		var present int64
		testutil.FailErr(t, "sum present files", f.sqlDB.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(retained_bytes), 0) FROM session_output_views WHERE session_id = ?`, f.sessionID).Scan(&present))
		if present+grant > limit {
			t.Fatalf("round %d: %d bytes of files beside a grant of %d, limit %d", round, present, grant, limit)
		}
		mgr.SettleLive(f.sessionID, next, 0)
	}
}

func TestUnreadableStoreIsNotAnEmptyFolder(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, 4*spaceBody, nil)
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
			mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes, nil)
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
