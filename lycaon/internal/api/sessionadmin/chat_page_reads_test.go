package sessionadmin_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var errUnreadable = errors.New("storage unreadable")

type pageRead struct{}

// failingReads counts the reads made for a page and fails one of them.
type failingReads struct {
	db.ReadHandle
	mu     sync.Mutex
	reads  int
	fail   int
	failed string
}

func (f *failingReads) refuse(ctx context.Context, query string) bool {
	if ctx.Value(pageRead{}) == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.reads != f.fail {
		return false
	}
	f.failed = query
	return true
}

func (f *failingReads) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if f.refuse(ctx, query) {
		return nil, errUnreadable
	}
	return f.ReadHandle.QueryContext(ctx, query, args...)
}

func (f *failingReads) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if f.refuse(ctx, query) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return f.ReadHandle.QueryRowContext(canceled, query, args...)
	}
	return f.ReadHandle.QueryRowContext(ctx, query, args...)
}

func (f *failingReads) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	if f.refuse(ctx, "read transaction") {
		return nil, errUnreadable
	}
	return f.ReadHandle.BeginReadTx(ctx)
}

// A chat is shown whole or not at all: whichever read fails, the answer is an
// error, never a chat that looks as if it lacked that part.
func TestChatReadsNeverHideAFailure(t *testing.T) {
	for _, page := range []string{"", "/bootstrap"} {
		t.Run("session"+page, func(t *testing.T) {
			reads := &failingReads{ReadHandle: testdbfixture.Open(t, "store.db")}
			repositories := store.NewSQL(reads)
			chat := contractfixture.CreateSessionAtPathOnServer(t, contractfixture.NewTestServer(t, contractfixture.WithSessionStore(repositories)), t.TempDir(), wire.SessionPostureBuild)
			// Each read of the page starts from a host that has cached nothing.
			read := func(fail int) *httptest.ResponseRecorder {
				server := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(store.NewSQL(reads)))
				contractfixture.DrainBackground(t, server)
				reads.reads, reads.fail = 0, fail
				request := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+chat.ID+page, nil)
				w := httptest.NewRecorder()
				server.ServeHTTP(w, request.WithContext(context.WithValue(request.Context(), pageRead{}, true)))
				return w
			}
			if w := read(0); w.Code != http.StatusOK {
				t.Fatalf("readable chat = %d %s", w.Code, w.Body.String())
			}
			total := reads.reads
			if total == 0 {
				t.Fatal("the chat was shown without a read")
			}
			for fail := 1; fail <= total; fail++ {
				if w := read(fail); w.Code != http.StatusInternalServerError {
					t.Errorf("read %d of %d failed and the chat was shown with %d: %s", fail, total, w.Code, reads.failed)
				}
			}
		})
	}
}

type fixedFrame struct {
	run wire.CoordinatorRunContext
	err error
}

func (f fixedFrame) BuildCoordinatorTurnFrame(context.Context, string, *wire.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.run}, f.err
}

// A run that cannot continue was read, and so was one whose host hold is
// unread: its chat opens and names it, so that a person can leave it.
func TestSessionBootstrapNamesARunThatCannotContinue(t *testing.T) {
	run := wire.CoordinatorRunContext{RunID: "run-1", WorkflowID: "review", CurrentPhase: "check"}
	for name, refusal := range map[string]error{
		"blocked review":       &runstate.NotRunnableError{RunID: run.RunID, Reason: runstate.ReviewBlockedReason},
		"unavailable workflow": &runstate.WorkflowVersionUnavailableError{WorkflowID: run.WorkflowID, Version: "1"},
		"missing phase":        &workflowdef.PhaseMissingError{WorkflowID: run.WorkflowID, Version: "1", Phase: run.CurrentPhase},
		"unread host hold":     &runstate.HostHoldUnreadError{Cause: runstate.Unread("host obligations of phase", errUnreadable)},
	} {
		t.Run(name, func(t *testing.T) {
			server, _, sess := contractfixture.NewCheckpointHandlerFixture(t)
			server.Admin.SessionAdmin.Bootstrap.Sessions.SetCoordinatorTurnFrameSource(fixedFrame{run: run, err: refusal})
			w := httptest.NewRecorder()
			server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/bootstrap", nil))
			var page wire.SessionBootstrap
			testutil.FailErr(t, "decode chat page", json.Unmarshal(w.Body.Bytes(), &page))
			if w.Code != http.StatusOK || page.Coordinator.RunID != run.RunID || page.Coordinator.WorkflowID != run.WorkflowID || page.Coordinator.CurrentPhase != run.CurrentPhase {
				t.Fatalf("chat page = %d with coordinator %+v, want %+v", w.Code, page.Coordinator, run)
			}
		})
	}
}

func TestBootstrapMarksMalformedWorkerBranch(t *testing.T) {
	server, _, sess := contractfixture.NewCheckpointHandlerFixture(t)
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, sess.ID, sess.ProjectID)
	svc := worker.NewSQLServices(database, 4)
	q := svc.Queue
	server.Admin.SessionAdmin.Bootstrap.Tasks = svc.Tasks
	enqueue := func(prompt string) string {
		id, err := q.Enqueue(t.Context(), wire.WorkerTask{
			ProjectID: sess.ProjectID, ParentSessionID: sess.ID, AgentType: "implementer",
			Prompt: prompt, Brief: prompt, ExecutionTarget: wire.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue worker", err)
		return id
	}
	bad, good := enqueue("one"), enqueue("two")
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_baselines(id,job_id,created_at) VALUES('bad',?,CURRENT_TIMESTAMP)`, bad)
	testutil.FailErr(t, "seed malformed identity", err)
	for _, field := range []string{"workspace_relpath", "workspace_baseline_id", "workspace_overlay_id"} {
		_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath=NULL, workspace_baseline_id=NULL, workspace_overlay_id=NULL, `+field+`='bad' WHERE id=?`, bad)
		testutil.FailErr(t, "damage workspace", err)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/bootstrap", nil))
		var page wire.SessionBootstrap
		testutil.FailErr(t, "decode bootstrap", json.Unmarshal(w.Body.Bytes(), &page))
		unreadable := make(map[string]bool, len(page.Workers))
		for _, job := range page.Workers {
			unreadable[job.ID] = job.WorkspaceKind == wire.WorkerWorkspaceKindUnreadable
		}
		if w.Code != http.StatusOK || !maps.Equal(unreadable, map[string]bool{bad: true, good: false}) {
			t.Errorf("%s bootstrap = %d workers=%+v", field, w.Code, page.Workers)
		}
	}
}
