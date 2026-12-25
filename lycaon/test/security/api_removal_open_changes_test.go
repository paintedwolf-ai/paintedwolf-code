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
	bound, err := jobs.SetWorkerWorkspace(t.Context(), w.job, filepath.Join(testbaseline.DataDir(t, database), "worker-branches", w.job),
		testbaseline.Durable(t, "root", database, w.job, dir))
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
		testutil.FailErr(t, "set merge status", jobs.SetMergeStatus(t.Context(), w.job, wire.WorkerMergeStatus(c.change)))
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
	testutil.FailErr(w.t, "open the change", jobs.SetMergeStatus(w.t.Context(), w.job, wire.WorkerMergeStatusPending))
	if _, claimed, err := jobs.BeginMergeApply(w.t.Context(), w.job); err != nil || !claimed {
		w.t.Fatalf("claim the merge = %v, %v", claimed, err)
	}
}

// writeInterruptedMerge leaves the merged file and the record of a crash.
func (w *openChangeWorld) writeInterruptedMerge(dir string) {
	w.t.Helper()
	host, err := project.EnsureHostDataDir(testbaseline.DataDir(w.t, w.h.Store.DB()), w.project.ID)
	testutil.FailErr(w.t, "open host data", err)
	name := sha256.Sum256([]byte(w.job))
	records := filepath.Join(host, "promote-transactions")
	testutil.FailErr(w.t, "create merge records", os.MkdirAll(records, 0o700))
	txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{
		Dir: filepath.Join(records, hex.EncodeToString(name[:])+".tx"),
		ID:  "job-" + hex.EncodeToString([]byte(w.job)),
	})
	testutil.FailErr(w.t, "begin the merge", err)
	testutil.FailErr(w.t, "write the merge", txn.ApplyChanges(w.t.Context(), map[string]string{"folder": dir}, []checkpoint.PlannedChange{{
		Path:   layeredfs.QualifiedPath{RootID: "folder", Rel: "note.txt"},
		Action: checkpoint.ActionWriteRegular, Mode: 0o600, MergedBytes: []byte(noteMerged),
	}}))
}

func (w *openChangeWorld) lapseClaim() {
	w.t.Helper()
	_, err := w.h.Store.DB().ExecContext(w.t.Context(),
		`UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, w.job)
	testutil.FailErr(w.t, "let the claim lapse", err)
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

func (w *openChangeWorld) remove(force bool) removalAnswer {
	w.t.Helper()
	removal := wire.ProjectRemovalRequest{Force: force}
	if !w.c.wholeProject {
		removal.RootID = w.project.Roots[0].ID
	}
	result, err := contractfixture.SettleRemoval(w.t.Context(), w.h.Server, w.project.ID, removal)
	testutil.FailErr(w.t, "remove", err)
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
			if got, ok := h.Workers.Queue.Get(w.job); ok && got.MergeStatus != wire.WorkerMergeStatusRejected {
				t.Errorf("change after the forced removal = %q; want it given up", got.MergeStatus)
			}
			w.requireFilesTold(plain, forced)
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
