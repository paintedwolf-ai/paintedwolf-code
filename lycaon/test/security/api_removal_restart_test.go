package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// restartWorld is a project with a worker still to run, a change whose merge a
// crash interrupted for good, and a chat that has neither.
type restartWorld struct {
	*openChangeWorld
	owner       *projectremoval.Owner
	waiting     string
	otherChat   string
	checkpoints string
}

func newRestartWorld(t *testing.T, h *wiring.Harness, base string, wholeProject bool) *restartWorld {
	t.Helper()
	w := &restartWorld{
		openChangeWorld: newOpenChangeWorld(t, h, base, openChangeCase{change: claimBeyondRollback, status: wire.WorkerStatusComplete, folders: 2, wholeProject: wholeProject}),
		owner:           h.Server.Admin.Project.Removal.Owner, waiting: "job-" + uuid.NewString(),
	}
	other, err := h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, w.project.ID)
	testutil.FailErr(t, "create another chat", err)
	w.otherChat = other.ID
	dir := filepath.Dir(w.note)
	_, err = h.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ID: w.waiting, ParentSessionID: w.chat, ProjectID: w.project.ID,
		WorkspaceRootID: w.project.Roots[0].ID, WorkspacePath: dir, AgentType: "implementer", Status: wire.WorkerStatusPending,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"other.txt"}},
	})
	testutil.FailErr(t, "enqueue a waiting worker", err)
	keys, _ := checkpoint.RootKeys(dir)
	w.checkpoints = filepath.Join(enginepaths.SessionCheckpointsRootUnder(testbaseline.DataDir(t, h.Store.DB())), keys[0])
	testutil.FailErr(t, "keep a checkpoint", os.MkdirAll(w.checkpoints, 0o700))
	run, remove, followUp := w.owner.Run, w.owner.Delete, w.owner.FollowUp
	t.Cleanup(func() { w.owner.Run, w.owner.Delete, w.owner.FollowUp = run, remove, followUp })
	return w
}

// crash sends a forced removal whose run ends where stop cuts it off, and
// returns its operation. stop replaces a step of the real removal.
func (w *restartWorld) crash(stop func(*projectremoval.Owner)) string {
	w.t.Helper()
	run, remove, followUp := w.owner.Run, w.owner.Delete, w.owner.FollowUp
	answered, stopped := make(chan struct{}), make(chan struct{})
	w.owner.Run = func(ctx context.Context, work func(context.Context)) {
		run(ctx, func(ctx context.Context) {
			defer close(stopped)
			<-answered
			work(ctx)
		})
	}
	stop(w.owner)
	request := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RemoveExtensions: []string{}, Force: true}
	if !w.c.wholeProject {
		request.RootID = w.project.Roots[0].ID
	}
	body, err := json.Marshal(request)
	testutil.FailErr(w.t, "encode the removal", err)
	w.call(http.MethodPost, "/removals", string(body), http.StatusAccepted)
	close(answered)
	<-stopped
	w.owner.Run, w.owner.Delete, w.owner.FollowUp = run, remove, followUp
	return request.OperationID
}

// startAgain does what a start does for removals.
func (w *restartWorld) startAgain() {
	w.t.Helper()
	testutil.FailErr(w.t, "start again", w.h.Server.Admin.Project.Removal.ResumeRemovals(w.t.Context()))
	contractfixture.DrainBackground(w.t, w.h.Server)
}

// notices returns what each chat was told about the removed folder.
func (w *restartWorld) notices(chat string) []string {
	w.t.Helper()
	rows, err := w.h.Store.DB().QueryContext(w.t.Context(), `SELECT content FROM messages WHERE session_id = ? AND host_signal_id = ?`, chat, string(anchor.ProjectRootDetachCanceled))
	testutil.FailErr(w.t, "read the notices", err)
	defer func() { testutil.FailErr(w.t, "close the notices", rows.Close()) }()
	var out []string
	for rows.Next() {
		var content string
		testutil.FailErr(w.t, "read a notice", rows.Scan(&content))
		out = append(out, content)
	}
	testutil.FailErr(w.t, "read the notices", rows.Err())
	return out
}

// requireTold holds each chat to one notice, or to none, and to no turn.
func (w *restartWorld) requireTold(want bool) {
	w.t.Helper()
	own, other := w.notices(w.chat), w.notices(w.otherChat)
	if !want {
		if len(own)+len(other) != 0 {
			w.t.Fatalf("told %q and %q; want nothing", own, other)
		}
		return
	}
	if len(own) != 1 || len(other) != 1 || own[0] == other[0] {
		w.t.Fatalf("told %q and %q; want one notice each, the first with the ended work", own, other)
	}
	if strings.Contains(strings.TrimSpace(other[0]), "\n") {
		w.t.Errorf("the chat without ended work reads %q; want one line", other[0])
	}
	for _, chat := range []string{w.chat, w.otherChat} {
		if sess, err := w.h.Store.Sessions.Get(w.t.Context(), chat); err != nil || sess.Status != wire.SessionStatusIdle {
			w.t.Errorf("chat after the notice = %+v, %v; want it idle", sess, err)
		}
	}
}

func (w *restartWorld) requireSettled(operation string, want bool) {
	w.t.Helper()
	var settled bool
	testutil.FailErr(w.t, "read the record", w.h.Store.DB().QueryRowContext(w.t.Context(), `SELECT settled FROM project_removals WHERE operation_id = ?`, operation).Scan(&settled))
	if settled != want {
		w.t.Fatalf("record settled = %v; want %v", settled, want)
	}
}

// outcome reads the operation as a client does, which knows only the wire form.
func (w *restartWorld) outcome(operation string) wire.ProjectRemovalResult {
	w.t.Helper()
	var result wire.ProjectRemovalResult
	decoder := json.NewDecoder(strings.NewReader(string(w.call(http.MethodGet, "/removals/"+operation, "", http.StatusOK))))
	decoder.DisallowUnknownFields()
	testutil.FailErr(w.t, "read the outcome", decoder.Decode(&result))
	return result
}

func (w *restartWorld) requireSubject(gone bool, result wire.ProjectRemovalResult) {
	w.t.Helper()
	project, root := "retained", ""
	if w.c.wholeProject && gone {
		project = "deleted"
	}
	if !w.c.wholeProject {
		root = map[bool]string{false: "retained", true: "removed"}[gone]
	}
	if result.Progress != nil || result.ProjectState != project || result.RootState != root {
		w.t.Fatalf("outcome = %+v; want project %q and folder %q", result, project, root)
	}
	if _, err := os.Stat(w.checkpoints); os.IsNotExist(err) != gone {
		w.t.Fatalf("checkpoints = %v with the subject gone = %v", err, gone)
	}
}

// The host can stop at any step of a removal. The next start says what became
// of the folder or project, never repeats the removal, and does the follow-up
// that is missing. What is still there can be removed by a new request.
func TestRestartAtEveryStepOfARemoval(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	during := func(change func(*projectremoval.Removal)) func(*projectremoval.Owner) {
		return func(o *projectremoval.Owner) {
			remove := o.Delete
			o.Delete = func(ctx context.Context, removal projectremoval.Removal) error {
				change(&removal)
				return remove(ctx, removal)
			}
		}
	}
	steps := []struct {
		name string
		stop func(*projectremoval.Owner)
		// stopped, closed and gone say what the crash left behind it.
		stopped, closed, gone bool
	}{
		{name: "accepted", stop: func(o *projectremoval.Owner) {
			o.Delete = func(context.Context, projectremoval.Removal) error { runtime.Goexit(); return nil }
		}},
		{name: "after the stops", stopped: true, stop: during(func(r *projectremoval.Removal) {
			record := r.LeavesChanged
			r.LeavesChanged = func(files []string) error {
				testutil.FailErr(t, "record the files", record(files))
				runtime.Goexit()
				return nil
			}
		})},
		{name: "changes closed and folder still there", stopped: true, closed: true, stop: during(func(r *projectremoval.Removal) {
			record := r.Owes
			r.Owes = func(owed projectremoval.FollowUp) error {
				testutil.FailErr(t, "record the follow-up", record(owed))
				runtime.Goexit()
				return nil
			}
		})},
		{name: "gone without its follow-up", stopped: true, closed: true, gone: true, stop: func(o *projectremoval.Owner) {
			o.FollowUp = func(context.Context, wire.ProjectRemovalResult, projectremoval.FollowUp) error {
				runtime.Goexit()
				return nil
			}
		}},
		{name: "follow-up done and not recorded", stopped: true, closed: true, gone: true, stop: func(o *projectremoval.Owner) {
			followUp := o.FollowUp
			o.FollowUp = func(ctx context.Context, result wire.ProjectRemovalResult, owed projectremoval.FollowUp) error {
				testutil.FailErr(t, "do the follow-up", followUp(ctx, result, owed))
				runtime.Goexit()
				return nil
			}
		}},
	}
	for _, step := range steps {
		for _, wholeProject := range []bool{false, true} {
			t.Run(step.name+"/"+map[bool]string{false: "folder", true: "project"}[wholeProject], func(t *testing.T) {
				w := newRestartWorld(t, h, httpSrv.URL, wholeProject)
				operation := w.crash(step.stop)
				w.startAgain()
				w.startAgain()

				w.requireSettled(operation, true)
				result := w.outcome(operation)
				w.requireSubject(step.gone, result)
				if step.stopped != (len(result.MergedFiles) == 1) {
					t.Errorf("files named = %q after a crash %s", result.MergedFiles, step.name)
				}
				if step.gone {
					if !wholeProject {
						w.requireTold(true)
					}
					return
				}
				w.requireTold(false)
				if task, ok := h.Workers.Queue.Get(w.waiting); !ok || (task.Status == wire.WorkerStatusCanceled) != step.stopped {
					t.Fatalf("waiting worker = %+v; stopped = %v", task, step.stopped)
				}
				if task, ok := h.Workers.Queue.Get(w.job); !ok || (task.MergeStatus == wire.WorkerMergeStatusRejected) != step.closed {
					t.Fatalf("change = %+v; closed = %v", task, step.closed)
				}
				again := w.remove(true)
				if !again.removed {
					t.Fatalf("a new removal: %s; want it done", again.text)
				}
				if !wholeProject {
					// The chat has the end of a change and of a worker on record already.
					w.requireTold(!step.closed)
				}
			})
		}
	}
}

// A chat that cannot be told keeps the record open and nothing else from its
// way. It is told at the first start that can, and a chat deleted by then counts as told.
func TestAChatThatCannotBeToldHoldsUpNothingElse(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "told later", true: "deleted meanwhile"}[deleted], func(t *testing.T) {
			w := newRestartWorld(t, h, httpSrv.URL, false)
			w.exec("refuse the notice", `CREATE TRIGGER refuse_notice BEFORE INSERT ON messages
				WHEN NEW.session_id = '`+w.otherChat+`' BEGIN SELECT RAISE(ABORT, 'notice refused'); END`)
			operation := w.crash(func(*projectremoval.Owner) {})
			for range 2 {
				w.requireSettled(operation, false)
				if result := w.outcome(operation); result.FailureCode != "" {
					t.Fatalf("outcome = %+v; want the removal done", result)
				}
				w.requireSubject(true, w.outcome(operation))
				if own, other := w.notices(w.chat), w.notices(w.otherChat); len(own) != 1 || len(other) != 0 {
					t.Fatalf("told %q and %q; want only the first chat", own, other)
				}
				w.startAgain()
			}
			// The project can still lose its other folder.
			var kept wire.Project
			testutil.FailErr(t, "decode the project", json.Unmarshal(w.call(http.MethodGet, "", "", http.StatusOK), &kept))
			w.project, w.c.folders = kept, 1
			if next := w.remove(true); !next.removed {
				t.Fatalf("another removal: %s; want it done", next.text)
			}
			w.exec("allow the notice", `DROP TRIGGER refuse_notice`)
			if deleted {
				got := httptest.NewRecorder()
				h.Server.ServeHTTP(got, AuthedRequest(t, http.MethodDelete, "/v1/sessions/"+w.otherChat, nil))
				if got.Code != http.StatusNoContent {
					t.Fatalf("delete chat status = %d body = %s", got.Code, got.Body.String())
				}
			}
			w.startAgain()
			w.requireSettled(operation, true)
			if !deleted {
				w.requireTold(true)
			}
		})
	}
}
