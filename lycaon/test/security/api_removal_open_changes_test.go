package security

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A change whose merge holds it is under a live claim, or a crash left the
// claim behind with files that can be restored, or that were edited since.
const (
	claimLive           = "claim live"
	claimExpired        = "claim expired"
	claimBeyondRollback = "claim beyond rollback"
)

const (
	noteBefore = "before the merge"
	noteMerged = "merged"
	noteEdited = "edited after the crash"
)

// openChangeCase is one worker's change in a project whose folder, or which
// itself, a person removes.
type openChangeCase struct {
	change       string
	status       wire.WorkerStatus
	folders      int
	wholeProject bool
	chatDeleted  bool
}

func (c openChangeCase) String() string {
	target, chat := "folder", "chat there"
	if c.wholeProject {
		target = "project"
	}
	if c.chatDeleted {
		chat = "chat deleted"
	}
	return fmt.Sprintf("%s/%s/%s/%s/%d", target, c.change, chat, c.status, c.folders)
}

func (c openChangeCase) open() bool {
	merge := wire.WorkerMergeStatus(c.change)
	return !slices.Contains(wire.AllWorkerMergeStatusValues(), merge) || merge.IsInFlight()
}

func openChangeCases() []openChangeCase {
	changes := []string{claimLive, claimExpired, claimBeyondRollback}
	for _, merge := range wire.AllWorkerMergeStatusValues() {
		if merge != wire.WorkerMergeStatusApplying {
			changes = append(changes, string(merge))
		}
	}
	var cases []openChangeCase
	for _, change := range changes {
		for _, chatDeleted := range []bool{false, true} {
			for i, status := range wire.WorkerStatusTerminalValues() {
				for _, folders := range []int{1, 2} {
					cases = append(cases, openChangeCase{change: change, status: status, folders: folders, chatDeleted: chatDeleted})
				}
				// An earlier removal can have left a project without folders.
				cases = append(cases, openChangeCase{change: change, status: status, folders: i % 3, wholeProject: true, chatDeleted: chatDeleted})
			}
		}
	}
	return cases
}

type openChangeWorld struct {
	t       *testing.T
	h       *wiring.Harness
	c       openChangeCase
	project wire.Project
	chat    string
	job     string
	note    string
}

// removalAnswer is what a person hears from one attempt.
type removalAnswer struct {
	removed bool
	busy    bool
	changes int
	// failed and stopped say how the workers of these changes ended.
	failed, stopped int
	merged          []string
	text            string
}

func newOpenChangeWorld(t *testing.T, h *wiring.Harness, base string, c openChangeCase) *openChangeWorld {
	t.Helper()
	dir := t.TempDir()
	w := &openChangeWorld{t: t, h: h, c: c, note: filepath.Join(dir, "note.txt"), job: "job-" + uuid.NewString()}
	testutil.FailErr(t, "write the note", os.WriteFile(w.note, []byte(noteBefore), 0o600))
	w.project = CreateAPIProjectAtPath(t, base, dir)
	for range c.folders - 1 {
		w.call(http.MethodPost, "/roots", `{"path":`+strconvQuote(t.TempDir())+`,"label":"other"}`, http.StatusCreated)
	}
	sess, err := h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, w.project.ID)
	testutil.FailErr(t, "create session", err)
	w.chat = sess.ID
	_, err = h.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ID: w.job, ParentSessionID: w.chat, ProjectID: w.project.ID,
		WorkspaceRootID: w.project.Roots[0].ID, WorkspacePath: dir, AgentType: "implementer", Status: c.status,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"note.txt"}},
	})
	testutil.FailErr(t, "enqueue", err)
	database := h.Store.DB()
	jobs := worker.NewSQLStore(database)
	branch := filepath.Join(testbaseline.DataDir(t, database), "worker-branches", w.job)
	testbaseline.RecordBranch(t, w.project.Roots[0].ID, dir, branch)
	bound, err := jobs.SetWorkerWorkspace(t.Context(), w.job, branch, testbaseline.Durable(t, w.project.Roots[0].ID, database, w.job, dir))
	if err != nil || !bound {
		t.Fatalf("bind the worker's workspace = %v, %v", bound, err)
	}
	switch c.change {
	case claimLive:
		w.beginMerge(jobs)
	case claimExpired, claimBeyondRollback:
		w.beginMerge(jobs)
		w.writeInterruptedMerge(dir)
		w.lapseClaim()
		if c.change == claimBeyondRollback {
			testutil.FailErr(t, "edit the note", os.WriteFile(w.note, []byte(noteEdited), 0o600))
		}
	default:
		_, err := database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = ? WHERE id = ?`, string(c.change), w.job)
		testutil.FailErr(t, "set merge status", err)
	}
	if c.chatDeleted {
		req := AuthedRequest(t, http.MethodDelete, "/v1/sessions/"+w.chat, nil)
		got := httptest.NewRecorder()
		h.Server.ServeHTTP(got, req)
		if got.Code != http.StatusNoContent {
			t.Fatalf("delete chat status = %d body = %s", got.Code, got.Body.String())
		}
	}
	if c.folders == 0 {
		_, err := database.ExecContext(t.Context(), `DELETE FROM project_roots WHERE project_id = ?`, w.project.ID)
		testutil.FailErr(t, "take the folder away", err)
	}
	return w
}

func (w *openChangeWorld) beginMerge(jobs *worker.SQLStore) {
	w.t.Helper()
	_, err := w.h.Store.DB().ExecContext(w.t.Context(), `UPDATE worker_jobs SET merge_status = ? WHERE id = ?`, string(wire.WorkerMergeStatusPending), w.job)
	testutil.FailErr(w.t, "open the change", err)
	if _, claimed, err := jobs.BeginMergeApply(w.t.Context(), w.job); err != nil || !claimed {
		w.t.Fatalf("claim the merge = %v, %v", claimed, err)
	}
}

// writeInterruptedMerge leaves the merged file and the record of a crash.
func (w *openChangeWorld) writeInterruptedMerge(dir string) {
	w.t.Helper()
	record := w.mergeRecord()
	testutil.FailErr(w.t, "create merge records", os.MkdirAll(filepath.Dir(record), 0o700))
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{
		Dir: record,
		ID:  "job-" + hex.EncodeToString([]byte(w.job)),
	})
	testutil.FailErr(w.t, "begin the merge", err)
	testutil.FailErr(w.t, "write the merge", txn.ApplyChanges(w.t.Context(), map[string]string{w.project.Roots[0].ID: dir}, []checkpoint.PlannedChange{{
		Path:   layeredfs.QualifiedPath{RootID: w.project.Roots[0].ID, Rel: "note.txt"},
		Action: checkpoint.ActionWriteRegular, Mode: 0o600, MergedBytes: []byte(noteMerged),
	}}, nil))
}

// mergeRecord is where the merge of the change keeps its transaction.
func (w *openChangeWorld) mergeRecord() string {
	w.t.Helper()
	host, err := project.EnsureHostDataDir(testbaseline.DataDir(w.t, w.h.Store.DB()), w.project.ID)
	testutil.FailErr(w.t, "open host data", err)
	name := sha256.Sum256([]byte(w.job))
	return filepath.Join(host, "promote-transactions", hex.EncodeToString(name[:])+".tx")
}

func (w *openChangeWorld) damageMergeRecord() {
	w.t.Helper()
	journal := filepath.Join(w.mergeRecord(), "transaction.json")
	if _, err := os.Stat(journal); err != nil {
		w.t.Fatalf("the merge has no record to damage: %v", err)
	}
	testutil.FailErr(w.t, "damage the merge record", os.WriteFile(journal, []byte("{"), 0o600))
}

// refuseClosing runs act while no change can be closed.
func (w *openChangeWorld) refuseClosing(act func()) {
	w.t.Helper()
	w.exec("refuse the closing", `CREATE TRIGGER refuse_closing BEFORE UPDATE OF merge_status ON worker_jobs
		WHEN NEW.merge_status = 'rejected' BEGIN SELECT RAISE(ABORT, 'closing refused'); END`)
	act()
	w.exec("allow the closing", `DROP TRIGGER refuse_closing`)
}

func (w *openChangeWorld) lapseClaim() {
	w.t.Helper()
	w.exec("let the claim lapse", `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, w.job)
}

func (w *openChangeWorld) exec(step, statement string, args ...any) {
	w.t.Helper()
	_, err := w.h.Store.DB().ExecContext(w.t.Context(), statement, args...)
	testutil.FailErr(w.t, step, err)
}

func (w *openChangeWorld) call(method, path, body string, want int) []byte {
	w.t.Helper()
	req := AuthedRequest(w.t, method, "/v1/projects/"+w.project.ID+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	got := httptest.NewRecorder()
	w.h.Server.ServeHTTP(got, req)
	if want != 0 && got.Code != want {
		w.t.Fatalf("%s %s = %d body = %s; want %d", method, path, got.Code, got.Body.String(), want)
	}
	return got.Body.Bytes()
}

// ask sends a plain removal. The request it returns confirms the work that the
// answer names.
func (w *openChangeWorld) ask() (wire.ProjectRemovalRequest, wire.ProjectRemovalResult) {
	w.t.Helper()
	var removal wire.ProjectRemovalRequest
	if !w.c.wholeProject {
		removal.RootID = w.project.Roots[0].ID
	}
	result, err := contractfixture.SettleRemoval(w.t.Context(), w.h.Server, w.project.ID, removal)
	testutil.FailErr(w.t, "ask for the removal", err)
	removal.Force, removal.DependentsDigest = true, result.DependentsDigest
	return removal, result
}

func (w *openChangeWorld) remove(force bool) removalAnswer {
	w.t.Helper()
	confirmed, result := w.ask()
	if force && confirmed.DependentsDigest != "" {
		var err error
		result, err = contractfixture.SettleRemoval(w.t.Context(), w.h.Server, w.project.ID, confirmed)
		testutil.FailErr(w.t, "remove", err)
	}
	removed := result.ProjectState == "deleted"
	if !w.c.wholeProject {
		var kept wire.Project
		testutil.FailErr(w.t, "decode the project", json.Unmarshal(w.call(http.MethodGet, "", "", http.StatusOK), &kept))
		if removed = len(kept.Roots) == w.c.folders-1; removed != (result.RootState == "removed") {
			w.t.Errorf("folders = %d after %+v", len(kept.Roots), result)
		}
	}
	return removalAnswer{
		removed: removed, busy: result.FailureCode == "root_busy", changes: result.Overlays,
		failed: result.FailedOverlays, stopped: result.CanceledOverlays,
		merged: result.MergedFiles, text: fmt.Sprintf("%+v", result),
	}
}

func (w *openChangeWorld) requireStays(attempt string, got removalAnswer) {
	w.t.Helper()
	if got.removed || !got.busy || got.changes != 1 {
		w.t.Fatalf("%s: %s; want it refused with the change named", attempt, got.text)
	}
	if got.failed != endedAs(w.c.status, wire.WorkerStatusFailed) || got.stopped != endedAs(w.c.status, wire.WorkerStatusCanceled) {
		w.t.Errorf("%s: %s; want it to say that the worker ended as %s", attempt, got.text, w.c.status)
	}
	if !w.c.chatDeleted {
		if _, err := w.h.Store.Sessions.Get(w.t.Context(), w.chat); err != nil {
			w.t.Errorf("%s: chat = %v; a removal that did not happen keeps the chats", attempt, err)
		}
	}
}

func endedAs(got, want wire.WorkerStatus) int {
	if got == want {
		return 1
	}
	return 0
}

// A folder or a project stays until the changes workers made have landed or
// been given up, whatever became of the worker and of its chat. A forced
// removal gives up each of them. Only a merge that runs right now keeps it, and
// the next attempt after that merge ends it.
func TestRemovalHeedsEveryOpenChange(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	for _, c := range openChangeCases() {
		t.Run(c.String(), func(t *testing.T) {
			w := newOpenChangeWorld(t, h, httpSrv.URL, c)
			plain := w.remove(false)
			if !c.open() {
				if !plain.removed {
					t.Fatalf("plain removal: %s; want it done", plain.text)
				}
				return
			}
			w.requireStays("plain removal", plain)
			forced := w.remove(true)
			if c.change == claimLive {
				w.requireStays("forced removal during a merge", forced)
				w.lapseClaim()
				forced = w.remove(true)
			}
			if !forced.removed {
				t.Fatalf("forced removal: %s; want it done", forced.text)
			}
			if got, ok := h.Workers.Tasks.Get(w.job); ok && got.MergeStatus != wire.WorkerMergeStatusRejected {
				t.Errorf("change after the forced removal = %q; want it given up", got.MergeStatus)
			}
			w.requireFilesTold(plain, forced)
		})
	}
}

// A change that cannot be closed keeps the folder or project, and the answer
// still names the files that its merge left changed.
func TestRemovalNamesMergedFilesWhenAChangeCannotBeClosed(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	for _, c := range []openChangeCase{
		{change: claimExpired, status: wire.WorkerStatusComplete, folders: 1},
		{change: claimBeyondRollback, status: wire.WorkerStatusComplete, folders: 1},
		{change: claimExpired, status: wire.WorkerStatusComplete, folders: 1, wholeProject: true},
		{change: claimBeyondRollback, status: wire.WorkerStatusComplete, folders: 1, wholeProject: true},
	} {
		t.Run(c.String(), func(t *testing.T) {
			w := newOpenChangeWorld(t, h, httpSrv.URL, c)
			var kept removalAnswer
			w.refuseClosing(func() { kept = w.remove(true) })
			w.requireStays("forced removal that cannot close the change", kept)
			if c.change == claimBeyondRollback {
				w.lapseClaim()
			}
			forced := w.remove(true)
			if !forced.removed {
				t.Fatalf("next forced removal: %s; want it done", forced.text)
			}
			w.requireFilesTold(kept, forced)
		})
	}
}

// Without a readable record nothing can be restored or named, so the change must
// not come back as an ordinary one: its merge stays an interrupted one.
func TestAChangeWithAnUnreadableMergeRecordIsNotReopened(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	for _, wholeProject := range []bool{false, true} {
		c := openChangeCase{change: claimExpired, status: wire.WorkerStatusComplete, folders: 1, wholeProject: wholeProject}
		t.Run(c.String(), func(t *testing.T) {
			w := newOpenChangeWorld(t, h, httpSrv.URL, c)
			w.damageMergeRecord()
			w.refuseClosing(func() { w.requireStays("forced removal that cannot close the change", w.remove(true)) })
			if got, ok := h.Workers.Tasks.Get(w.job); !ok || got.MergeStatus != wire.WorkerMergeStatusApplying {
				t.Fatalf("change = %+v; want its merge still open", got)
			}
			w.lapseClaim()
			if forced := w.remove(true); !forced.removed {
				t.Fatalf("next forced removal: %s; want it done", forced.text)
			}
			if got, err := os.ReadFile(w.note); err != nil || string(got) != noteMerged {
				t.Errorf("note = %q, %v; want it left as merged", got, err)
			}
		})
	}
}

// requireFilesTold holds the note to its last text, and a merge that cannot be
// undone to be told before and after the removal.
func (w *openChangeWorld) requireFilesTold(plain, forced removalAnswer) {
	w.t.Helper()
	want, told := noteBefore, 0
	if w.c.change == claimBeyondRollback {
		want, told = noteEdited, 1
	}
	if got, err := os.ReadFile(w.note); err != nil || string(got) != want {
		w.t.Errorf("note = %q, %v; want %q", got, err, want)
	}
	for _, answer := range []removalAnswer{plain, forced} {
		if len(answer.merged) != told || told == 1 && !strings.HasSuffix(answer.merged[0], "note.txt") {
			w.t.Errorf("files named as merged = %q; want %d", answer.merged, told)
		}
	}
}
