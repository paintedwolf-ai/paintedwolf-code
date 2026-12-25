package workers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// changingProject runs one worker under the host's own poller while the project
// changes. Its model answers the worker's calls in order.
type changingProject struct {
	*workerFlow
	gate  *project.MutationGate
	calls atomic.Int32
}

func newChangingProject(t *testing.T, answer func(ctx context.Context, call int) modelcall.Completion) *changingProject {
	t.Helper()
	p := &changingProject{}
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop(), wiring.WithLLMClient(&continuityReplayClient{
		workerFn: func(ctx context.Context, _ string, _ modelcall.CompletionRequest) modelcall.Completion {
			return answer(ctx, int(p.calls.Add(1)))
		},
	}))
	p.workerFlow = workerFlowOn(t, h, "changing")
	p.gate = h.Server.Admin.Project.Promotion.MutationGate
	p.seed("notes.txt", "one\n")
	return p
}

func (p *changingProject) startReader() string {
	p.t.Helper()
	p.start("reader", "path-explorer", "Read notes.txt.")
	tasks, err := p.h.Workers.Tasks.ListBySession(p.ctx, p.sess.ProjectID, p.sess.ID)
	testutil.FailErr(p.t, "list the workers", err)
	if len(tasks) != 1 {
		p.t.Fatalf("workers = %d, want one", len(tasks))
	}
	return tasks[0].ID
}

func (p *changingProject) task(job string) *api.WorkerTask {
	p.t.Helper()
	task, ok, err := p.h.Workers.Tasks.ReadTask(p.ctx, job)
	if err != nil || !ok {
		p.t.Fatalf("read worker %s = %v, %v", job, ok, err)
	}
	return task
}

func (p *changingProject) change() (drained func(context.Context) error) {
	p.t.Helper()
	drained, err := p.gate.BeginDrainingMutation(p.sess.ProjectID)
	testutil.FailErr(p.t, "change the project", err)
	return drained
}

// attempts are the worker's attempts, without the ones that ended in a wait.
func (p *changingProject) attempts(job string) []string {
	p.t.Helper()
	rows, err := p.h.DB.QueryContext(p.ctx, `SELECT status FROM worker_attempts WHERE worker_job_id = ? AND status != 'suspended' ORDER BY attempt`, job)
	testutil.FailErr(p.t, "read the attempts", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var status string
		testutil.FailErr(p.t, "read an attempt", rows.Scan(&status))
		out = append(out, status)
	}
	testutil.FailErr(p.t, "read the attempts", rows.Err())
	return out
}

// awaitTurnAtGate returns once the worker's turn has met the closed gate.
func (p *changingProject) awaitTurnAtGate(job string) {
	p.t.Helper()
	testutil.WaitFor(p.t, "the worker's turn waits for the project", func() bool {
		task, attempts := p.task(job), p.attempts(job)
		if task.Status.IsTerminal() || len(attempts) > 1 || slices.Contains(attempts, "retryable_failed") {
			p.t.Fatalf("the change of the project cost the worker its turn: status %s, attempts %v", task.Status, attempts)
		}
		return p.gate.MutationDrained(p.sess.ProjectID) && task.Status == api.WorkerStatusRunning &&
			p.h.Sessions.Manager.Runner.Execution.Running(task.ChildSessionID)
	})
}

func (p *changingProject) requireOneAttempt(job string, status api.WorkerStatus, attempt string) {
	p.t.Helper()
	testutil.WaitFor(p.t, "the worker ends", func() bool { return p.task(job).Status.IsTerminal() })
	if got := p.task(job); got.Status != status {
		p.t.Errorf("worker = %s (%+v), want %s", got.Status, got.Result, status)
	}
	if got := p.attempts(job); !slices.Equal(got, []string{attempt}) {
		p.t.Errorf("attempts = %v, want one that %s", got, attempt)
	}
}

func calling(call api.ToolCall) modelcall.Completion {
	return modelcall.Completion{ToolCalls: []api.ToolCall{call}}
}

func reportsAtOnce(context.Context, int) modelcall.Completion {
	return calling(delivers("complete", "Read the notes."))
}

// A project that changes for a moment, as when a removal only asks its question,
// costs no worker an attempt: the turn starts once the change ends.
func TestAProjectChangeCostsAWorkerNoAttempt(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")

	t.Run("queued", func(t *testing.T) {
		p := newChangingProject(t, reportsAtOnce)
		job := p.startReader()
		p.change()
		p.h.Start(t)
		p.awaitTurnAtGate(job)
		p.requireClaimRenewed(job)
		p.gate.EndMutation(p.sess.ProjectID)
		p.requireOneAttempt(job, api.WorkerStatusComplete, "succeeded")
	})

	t.Run("wait ended", func(t *testing.T) {
		p := newChangingProject(t, func(_ context.Context, call int) modelcall.Completion {
			if call > 1 {
				return calling(delivers("complete", "Read the notes."))
			}
			wait := reads("notes.txt")
			wait.Args = map[string]any{"command": "while [ ! -f go ]; do sleep 0.05; done; cat notes.txt", "until_complete": true}
			return calling(wait)
		})
		job := p.startReader()
		p.h.Start(t)
		testutil.WaitFor(t, "the worker waits for its command", func() bool { return p.task(job).Status == api.WorkerStatusWaiting })
		testutil.FailErr(t, "end the turn before the wait", p.change()(p.ctx))
		testutil.FailErr(t, "end the command", os.WriteFile(filepath.Join(p.dir, "go"), nil, 0o600))
		p.awaitTurnAtGate(job)
		p.gate.EndMutation(p.sess.ProjectID)
		p.requireOneAttempt(job, api.WorkerStatusComplete, "succeeded")
	})

	t.Run("closing report", func(t *testing.T) {
		working, proceed := make(chan struct{}), make(chan struct{})
		var reopened atomic.Bool
		p := newChangingProject(t, func(ctx context.Context, call int) modelcall.Completion {
			if reopened.Load() {
				return calling(delivers("partial", "Read half of the notes."))
			}
			// Its working turn ends without a report, so the host asks in a turn of its own.
			if call > 1 {
				return modelcall.Completion{Content: "I read half of the notes."}
			}
			close(working)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
			return calling(reads("notes.txt"))
		})
		job := p.startReader()
		p.h.Start(t)
		testutil.AwaitClosed(t, "the worker works", working)
		testutil.FailErr(t, "ask for the closing report", p.h.Sessions.Manager.Workers.Cancel.Register(p.task(job).ChildSessionID, job, "scope changed"))
		p.change()
		close(proceed)
		p.awaitTurnAtGate(job)
		reopened.Store(true)
		p.gate.EndMutation(p.sess.ProjectID)
		p.requireOneAttempt(job, api.WorkerStatusCanceled, "canceled")
		if result := p.task(job).Result; result == nil || result.CompletionReport == nil {
			t.Errorf("result = %+v, want the closing report", result)
		}
	})
}

// requireClaimRenewed sees the poller extend the claim it holds, which keeps
// the job from being taken over as lost however long the change lasts.
func (p *changingProject) requireClaimRenewed(job string) {
	p.t.Helper()
	claim := func() (token, lease string) {
		testutil.FailErr(p.t, "read the claim", p.h.DB.QueryRowContext(p.ctx,
			`SELECT claim_token, lease_expires_at FROM worker_jobs WHERE id = ?`, job).Scan(&token, &lease))
		return token, lease
	}
	token, lease := claim()
	testutil.WaitFor(p.t, "the claim of the waiting worker is renewed", func() bool {
		held, extended := claim()
		if held != token {
			p.t.Fatal("the claim of the waiting worker was taken over")
		}
		return extended > lease
	})
}

type duringRemoval struct{}

// removalRegistry runs what the request carries once the removal holds the
// project and before it looks at the workers.
type removalRegistry struct{ project.Registry }

func (r removalRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	if during, ok := ctx.Value(duringRemoval{}).(func()); ok {
		during()
	}
	return r.Registry.Get(ctx, id)
}

// A removal and the turn that waits for it do not wait for each other: the plain
// one asks and leaves the worker to run, the forced one ends it before its turn.
func TestARemovalMeetsAWorkerThatWaitsForIt(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	for name, force := range map[string]bool{"plain": false, "forced": true} {
		t.Run(name, func(t *testing.T) {
			p := newChangingProject(t, reportsAtOnce)
			roots := p.h.Server.Admin.Project.Roots
			registered, err := roots.Registry.Get(p.ctx, p.sess.ProjectID)
			testutil.FailErr(t, "read the project", err)
			roots.Registry = removalRegistry{roots.Registry}
			p.h.Start(t)

			var job string
			during := func() {
				if job == "" {
					job = p.startReader()
					p.awaitTurnAtGate(job)
				}
			}
			path := "/v1/projects/" + p.sess.ProjectID + "/roots/" + registered.Roots[0].ID
			if force {
				path += "?force=true"
			}
			req := httptest.NewRequestWithContext(context.WithValue(p.ctx, duringRemoval{}, during), http.MethodDelete, path, nil)
			req.Header.Set("Authorization", "Bearer "+p.h.APIToken)
			answer := httptest.NewRecorder()
			p.h.Server.ServeHTTP(answer, req)

			if force {
				if answer.Code != http.StatusOK {
					t.Fatalf("forced removal = %d %s", answer.Code, answer.Body.String())
				}
				p.requireOneAttempt(job, api.WorkerStatusCanceled, "canceled")
				if got := p.calls.Load(); got != 0 {
					t.Errorf("the stopped worker asked its model %d times, want none", got)
				}
				return
			}
			var busy struct {
				Code    string `json:"code"`
				Details struct {
					Workers []struct {
						JobID string `json:"job_id"`
					} `json:"workers"`
				} `json:"details"`
			}
			testutil.FailErr(t, "read the answer", json.Unmarshal(answer.Body.Bytes(), &busy))
			if busy.Code != string(api.ApiErrorCodeRootBusy) || len(busy.Details.Workers) != 1 || busy.Details.Workers[0].JobID != job {
				t.Fatalf("plain removal = %d %s, want the question to name the worker", answer.Code, answer.Body.String())
			}
			p.requireOneAttempt(job, api.WorkerStatusComplete, "succeeded")
		})
	}
}
