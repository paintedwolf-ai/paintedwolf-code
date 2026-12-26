package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	// restore puts the real steps of the removal back.
	restore func()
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
	run, remove, tell, cleanUp := w.owner.Run, w.owner.Delete, w.owner.Tell, w.owner.CleanUp
	w.restore = func() { w.owner.Run, w.owner.Delete, w.owner.Tell, w.owner.CleanUp = run, remove, tell, cleanUp }
	t.Cleanup(w.restore)
	return w
}

// crash sends a forced removal whose run ends where stop cuts it off, and
// returns its operation. stop replaces a step of the real removal.
func (w *restartWorld) crash(stop func(*projectremoval.Owner)) string {
	w.t.Helper()
	run := w.owner.Run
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
	w.restore()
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
			o.Tell = func(context.Context, wire.ProjectRemovalResult, projectremoval.FollowUp, projectremoval.ChatNotice) error {
				runtime.Goexit()
				return nil
			}
			o.CleanUp = func(context.Context, wire.ProjectRemovalResult, []string) error { runtime.Goexit(); return nil }
		}},
		{name: "one step of the follow-up done and not recorded", stopped: true, closed: true, gone: true, stop: func(o *projectremoval.Owner) {
			tell, cleanUp := o.Tell, o.CleanUp
			o.Tell = func(ctx context.Context, result wire.ProjectRemovalResult, owed projectremoval.FollowUp, chat projectremoval.ChatNotice) error {
				testutil.FailErr(t, "tell a chat", tell(ctx, result, owed, chat))
				runtime.Goexit()
				return nil
			}
			o.CleanUp = func(ctx context.Context, result wire.ProjectRemovalResult, paths []string) error {
				testutil.FailErr(t, "clean up", cleanUp(ctx, result, paths))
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

// refuseNotice keeps messages out of the other chat until allow is called.
func (w *restartWorld) refuseNotice() (allow func()) {
	w.t.Helper()
	w.exec("refuse the notice", `CREATE TRIGGER refuse_notice BEFORE INSERT ON messages
		WHEN NEW.session_id = '`+w.otherChat+`' BEGIN SELECT RAISE(ABORT, 'notice refused'); END`)
	allow = func() {
		w.t.Helper()
		// The context of a test has ended when its cleanup runs.
		_, err := w.h.Store.DB().ExecContext(context.WithoutCancel(w.t.Context()), `DROP TRIGGER IF EXISTS refuse_notice`)
		testutil.FailErr(w.t, "allow the notice", err)
	}
	w.t.Cleanup(allow)
	return allow
}

// A chat that cannot be told keeps the record open and nothing else from its
// way. It is told at the first start that can, or by its next turn ahead of the
// prompt. A chat deleted by then counts as told.
func TestAChatThatCannotBeToldHoldsUpNothingElse(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	for _, then := range []string{"told at a start", "told by its turn", "deleted meanwhile"} {
		t.Run(then, func(t *testing.T) {
			w := newRestartWorld(t, h, httpSrv.URL, false)
			allow := w.refuseNotice()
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
			allow()
			switch then {
			case "deleted meanwhile":
				got := httptest.NewRecorder()
				h.Server.ServeHTTP(got, AuthedRequest(t, http.MethodDelete, "/v1/sessions/"+w.otherChat, nil))
				if got.Code != http.StatusNoContent {
					t.Fatalf("delete chat status = %d body = %s", got.Code, got.Body.String())
				}
				w.startAgain()
			case "told by its turn":
				_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), w.otherChat, "hello")
				testutil.FailErr(t, "send a prompt", err)
				w.requireBefore(w.otherChat, "the prompt", func(m wire.Message) bool { return m.Role == wire.MessageRoleUser && m.Content == "hello" }, false)
			default:
				w.startAgain()
				w.requireTold(true)
			}
			w.requireSettled(operation, true)
			if own, other := w.notices(w.chat), w.notices(w.otherChat); len(own) != 1 || (len(other) == 1) != (then != "deleted meanwhile") {
				t.Fatalf("told %q and %q; want one notice each", own, other)
			}
		})
	}
}

// requireBefore holds the notice in the chat to one side of another message.
func (w *restartWorld) requireBefore(chat, what string, other func(wire.Message) bool, noticeLast bool) {
	w.t.Helper()
	messages, err := w.h.Store.Transcript.GetMessages(w.t.Context(), chat)
	testutil.FailErr(w.t, "read the chat", err)
	notice := slices.IndexFunc(messages, func(m wire.Message) bool { return m.HostSignalID == string(anchor.ProjectRootDetachCanceled) })
	at := slices.IndexFunc(messages, other)
	if notice < 0 || at < 0 || (notice > at) != noticeLast {
		w.t.Fatalf("notice at %d and %s at %d; want the notice last = %v in %+v", notice, what, at, noticeLast, messages)
	}
}

// openCall leaves a tool call of the chat without its result, as a stopped turn does.
func (w *restartWorld) openCall(chat string) {
	w.t.Helper()
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		w.t.Fatal("command contract is not declared")
	}
	message := uuid.NewString()
	testutil.FailErr(w.t, "write the call", w.h.Store.Transcript.AppendMessages(w.t.Context(), chat, wire.Message{
		ID: message, Role: wire.MessageRoleAssistant, Kind: wire.MessageKindDraft, Content: "working",
		ToolCalls: []wire.ToolCall{{ID: "call-open", Name: "command"}},
	}))
	_, err := w.h.Sessions.Invocations.Begin(w.t.Context(), invocation.Start{
		ProjectID: w.project.ID, SessionID: chat, AssistantMessageID: message, ToolCallID: "call-open", ToolName: "command",
		Args: map[string]any{"command": "sleep 600"}, Contract: contract,
	})
	testutil.FailErr(w.t, "begin the call", err)
}

func isOpenCallResult(m wire.Message) bool {
	return m.ToolResult != nil && m.ToolResult.ToolCallID == "call-open"
}

// The notice stands after the results of the calls that the chat made before,
// whether the removal writes it or the start of the next host.
func TestTheNoticeStandsAfterTheResultOfAnOpenCall(t *testing.T) {
	dir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(dir, "config"))
	h := wiring.BuildForTestAt(t, dir)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)

	settled := newRestartWorld(t, h, httpSrv.URL, false)
	settled.openCall(settled.chat)
	_, err := h.Sessions.Invocations.InterruptRunning(t.Context())
	testutil.FailErr(t, "end the call", err)
	if got := settled.remove(true); !got.removed {
		t.Fatalf("removal: %s; want it done", got.text)
	}
	settled.requireBefore(settled.chat, "the result", isOpenCallResult, true)

	cut := newRestartWorld(t, h, httpSrv.URL, false)
	cut.openCall(cut.chat)
	operation := cut.crash(func(o *projectremoval.Owner) {
		o.Tell = func(context.Context, wire.ProjectRemovalResult, projectremoval.FollowUp, projectremoval.ChatNotice) error {
			runtime.Goexit()
			return nil
		}
	})
	httpSrv.Close()
	testutil.FailErr(t, "stop the host", h.Close())
	cut.h = wiring.BuildForTestAt(t, dir)
	contractfixture.DrainBackground(t, cut.h.Server)
	cut.requireSettled(operation, true)
	cut.requireTold(true)
	cut.requireBefore(cut.chat, "the result", isOpenCallResult, true)
}
