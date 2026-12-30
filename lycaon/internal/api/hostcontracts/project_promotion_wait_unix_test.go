//go:build unix

package hostcontracts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// projectWork is the work of a project's workers.
type projectWork struct {
	mu    sync.Mutex
	tasks []wire.WorkerTask
}

func (w *projectWork) set(tasks ...wire.WorkerTask) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tasks = tasks
}

// List answers like the store: without statuses it lists every task.
func (w *projectWork) List(_ context.Context, _ string, statuses ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.tasks), func(task wire.WorkerTask) bool {
		return len(statuses) > 0 && !slices.Contains(statuses, task.Status)
	}), nil
}

// chatModel is the model of the project's chat; each call runs during first.
type chatModel struct {
	*llm.MockProvider
	during func(context.Context)
}

func (m chatModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	m.during(ctx)
	return m.MockProvider.Complete(ctx, req)
}

func (m chatModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	m.during(ctx)
	return m.MockProvider.Stream(ctx, req)
}

type busyProject struct {
	*testing.T
	srv         *hostapi.Server
	store       db.Handle
	project     *project.Project
	host        *session.Host
	session     *wire.Session
	work        *projectWork
	processes   *bgprocess.Registry
	settled     chan struct{}
	destination string
}

func newBusyProject(t *testing.T, opts ...contractfixture.TestDeps) *busyProject {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	b := &busyProject{T: t, work: &projectWork{}, settled: make(chan struct{}, 1), destination: t.TempDir()}
	var sessions interface {
		Create(context.Context, wire.CreateSessionRequest, string) (*wire.Session, error)
	}
	srv, reg := contractfixture.NewProjectOverlayTestServer(t, append(opts, func(deps *hostapi.Dependencies) {
		b.store = deps.Core.Store.DB()
		sessions = deps.Core.Store.Sessions
	})...)
	b.srv = srv
	b.host = srv.Admin.Project.Promotion.Sessions
	host := b.host
	b.processes = bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 1}, bgprocess.Hooks{
		Complete: func(ctx context.Context, completion bgprocess.Completion) {
			host.Processes.HandleCommandCompletion(ctx, completion)
			b.settled <- struct{}{}
		},
	})
	t.Cleanup(func() { _ = b.processes.Lifecycle.Close(context.WithoutCancel(t.Context())) })
	host.SetBackgroundRegistry(b.processes)
	host.ProjectControl.SetWorkers(b.work)

	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))
	b.project = p
	b.session, err = sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create chat", err)
	return b
}

func (b *busyProject) setChat(status string) {
	b.Helper()
	_, err := b.store.ExecContext(b.Context(), `UPDATE sessions SET status = ? WHERE id = ?`, status, b.session.ID)
	testutil.FailErr(b.T, "set chat status", err)
}

func (b *busyProject) giveWorker(status wire.WorkerStatus, merge wire.WorkerMergeStatus) {
	b.work.set(wire.WorkerTask{
		ID: "job", ProjectID: b.project.ID, ParentSessionID: b.session.ID, Status: status, MergeStatus: merge,
		OverlayID: "overlay", WorkerFolders: wire.WorkerFolders{WorkspaceRoot: b.TempDir()}, WorkspaceRootID: b.project.Roots[0].ID, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
	})
}

// startTurn runs a turn of the chat, whose model calls during, and returns what
// waits for its end.
func (b *busyProject) startTurn(during func(context.Context)) (wait func()) {
	b.Helper()
	b.host.Coordinator.Model.LLM = chatModel{MockProvider: llm.NewMockProvider(nil), during: during}
	ended := make(chan error, 1)
	go func() {
		_, err := b.host.Submissions.Prompt(b.Context(), b.session.ID, "hello")
		ended <- err
	}()
	return func() {
		b.Helper()
		testutil.FailErr(b.T, "run the turn", <-ended)
		b.host.Coordinator.WaitForTurns(b.Context())
	}
}

func (b *busyProject) startServer() (handle string) {
	b.Helper()
	root := b.project.Roots[0].Path
	handle, err := b.processes.StartPipeline(b.Context(), bgprocess.PipelineSpec{
		SessionID: b.session.ID, ProjectID: b.project.ID, Runner: hostcmd.NewRunner(), Mode: bgprocess.JobModeBackground, Cwd: root,
		Request: hostcmd.Request{
			Launch: exec.HostLaunch("server"), ProjectDir: root,
			Stages: []exec.Stage{{Name: "sleep", Args: []string{"600"}}},
		},
	})
	testutil.FailErr(b.T, "start a server", err)
	return handle
}

func (b *busyProject) stopServer(handle string) {
	b.Helper()
	_, err := b.processes.Lifecycle.StopProjectProcess(b.project.ID, handle, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(b.T, "stop the server", err)
	<-b.settled
}

func (b *busyProject) cancelSave() {
	b.Helper()
	w := httptest.NewRecorder()
	b.srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+b.project.ID+"/promotion", nil))
	if w.Code != http.StatusNoContent {
		b.Errorf("cancel status = %d body = %s", w.Code, w.Body.String())
	}
}

func (b *busyProject) requireAccepted() {
	b.Helper()
	if code := requestPromotion(b.Context(), b.srv, b.project.ID, b.destination); code != http.StatusAccepted {
		b.Fatalf("save status = %d want accepted", code)
	}
}

func (b *busyProject) requireWaitsFor(want string) {
	b.Helper()
	w := httptest.NewRecorder()
	b.srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+b.project.ID, nil))
	var got struct {
		Promotion struct {
			WaitingFor   string `json:"waiting_for"`
			RecoveryCode string `json:"recovery_code"`
		} `json:"promotion"`
	}
	testutil.FailErr(b.T, "read project", json.Unmarshal(w.Body.Bytes(), &got))
	if got.Promotion.WaitingFor != want || got.Promotion.RecoveryCode != "" {
		b.Errorf("project waits for %q and stopped with %q, want it to wait for %q", got.Promotion.WaitingFor, got.Promotion.RecoveryCode, want)
	}
}

func (b *busyProject) settle() wire.Project {
	b.Helper()
	testutil.FailErr(b.T, "wait for the background", b.srv.WaitForBackground(b.Context()))
	return readProject(b.T, b.srv, b.project.ID)
}

func (b *busyProject) requireSaved() {
	b.Helper()
	if got := b.settle(); got.IsDraft || got.Promotion != nil {
		b.Fatalf("the save did not go on once the project was free: %#v", got.Promotion)
	}
}

// requireSavedAtOnce saves a project that nothing holds up.
func (b *busyProject) requireSavedAtOnce() {
	b.Helper()
	if code := requestPromotion(b.Context(), b.srv, b.project.ID, b.destination); code != http.StatusCreated {
		b.Fatalf("save status = %d want created", code)
	}
	b.requireSaved()
}

func (b *busyProject) requireNotSaved() {
	b.Helper()
	got := b.settle()
	entries, err := os.ReadDir(b.destination)
	testutil.FailErr(b.T, "read chosen folder", err)
	if !got.IsDraft || got.Promotion != nil || len(entries) != 0 {
		b.Fatalf("a canceled save went on: promotion %#v, folder %v", got.Promotion, entries)
	}
}

// projectUse begins one use of a project and returns its end.
type projectUse struct {
	name, waitsFor string
	begin          func(*busyProject) (end func())
}

// projectUses are the ways a project is in use. Each ends as in the product, so
// that nothing here tells the save about it.
var projectUses = []projectUse{
	{"request", "in_use", func(b *busyProject) func() {
		release, err := b.srv.Admin.Project.Promotion.MutationGate.BeginRuntime(b.project.ID)
		testutil.FailErr(b.T, "begin a request", err)
		return release
	}},
	{"chat", "chat", func(b *busyProject) func() {
		started, answer := make(chan struct{}), make(chan struct{})
		var once sync.Once
		wait := b.startTurn(func(context.Context) {
			once.Do(func() { close(started) })
			<-answer
		})
		<-started
		return func() {
			close(answer)
			wait()
		}
	}},
	{"stopped chat", "chat", func(b *busyProject) func() {
		b.setChat("busy")
		return func() {
			err := b.host.Stops.Abort(b.Context(), b.session.ID, "stopped by the person")
			testutil.FailErr(b.T, "stop the chat", err)
		}
	}},
	{"message that ends without a turn", "chat", func(b *busyProject) func() {
		id := uuid.NewString()
		in := promptinput.Input{TurnKind: turnkind.User, Text: "hello"}
		_, _, err := b.host.Submissions.AdmitPrompt(b.Context(), b.session.ID, id, in, in)
		testutil.FailErr(b.T, "admit a message", err)
		return func() {
			err := b.host.Submissions.AbandonPromptSubmission(b.Context(), id, os.ErrNotExist)
			testutil.FailErr(b.T, "give up the message", err)
		}
	}},
	{"worker", "worker", func(b *busyProject) func() {
		b.giveWorker(wire.WorkerStatusRunning, "")
		return func() {
			b.work.set()
			outcomes := &worker.SessionOutcomeBridge{Workers: b.host.Coordinator.Workers}
			outcomes.OnOutcomeDelivered(b.Context(), wire.WorkerTask{ID: "job", ParentSessionID: b.session.ID})
		}
	}},
	{"changes of a worker", "changes", func(b *busyProject) func() {
		b.giveWorker(wire.WorkerStatusComplete, wire.WorkerMergeStatusPending)
		// The chat decides about them in a turn.
		return func() { b.startTurn(func(context.Context) { b.work.set() })() }
	}},
	{"command", "command", func(b *busyProject) func() {
		handle := b.startServer()
		return func() { b.stopServer(handle) }
	}},
	{"command of a deleted chat", "command", func(b *busyProject) func() {
		b.startServer()
		return func() {
			err := b.host.Chats.Delete(b.Context(), b.session.ID)
			testutil.FailErr(b.T, "delete the chat", err)
		}
	}},
}

// declaredWaits are the names that the wire contract has for what a save waits for.
func declaredWaits(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "docs", "openapi.yaml"))
	testutil.FailErr(t, "read the wire contract", err)
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []string `yaml:"enum"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	testutil.FailErr(t, "parse the wire contract", yaml.Unmarshal(raw, &spec))
	return spec.Components.Schemas["ProjectPromotion"].Properties["waiting_for"].Enum
}

func TestSaveWaitsForWhateverUsesTheProject(t *testing.T) {
	declared := declaredWaits(t)
	if len(declared) == 0 {
		t.Fatal("the wire contract names nothing that a save waits for")
	}
	for _, wait := range declared {
		if !slices.ContainsFunc(projectUses, func(use projectUse) bool { return use.waitsFor == wait }) {
			t.Errorf("no use of a project here makes a save wait for %q", wait)
		}
	}
	for _, use := range projectUses {
		t.Run(use.name, func(t *testing.T) {
			b := newBusyProject(t)
			end := use.begin(b)
			b.requireAccepted()
			b.requireWaitsFor(use.waitsFor)
			end()
			b.requireSaved()
		})
		t.Run(use.name+"/canceled", func(t *testing.T) {
			b := newBusyProject(t)
			end := use.begin(b)
			b.requireAccepted()
			b.cancelSave()
			end()
			b.requireNotSaved()
		})
	}
}

func TestRetryInABusyProjectWaits(t *testing.T) {
	b := newBusyProject(t)
	theirs := filepath.Join(b.destination, "theirs.txt")
	b.queueSave()
	testutil.FailErr(t, "occupy the folder", os.WriteFile(theirs, nil, 0o600))
	requestPromotion(t.Context(), b.srv, b.project.ID, b.destination)
	if got := readProject(t, b.srv, b.project.ID); got.Promotion == nil || got.Promotion.RecoveryCode == "" {
		t.Fatalf("the save did not stop: %#v", got.Promotion)
	}
	testutil.FailErr(t, "empty the folder", os.Remove(theirs))

	handle := b.startServer()
	b.requireAccepted()
	b.requireWaitsFor("command")
	b.stopServer(handle)
	b.requireSaved()
}

// readHookRegistry calls after once a project was read; an error it returns is
// that read's failure.
type readHookRegistry struct {
	project.Registry
	after func() error
}

func (r readHookRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	p, err := r.Registry.Get(ctx, id)
	if hookErr := r.after(); hookErr != nil {
		return nil, hookErr
	}
	return p, err
}

func (b *busyProject) queueSave() {
	b.Helper()
	_, err := b.srv.Admin.Project.Promotion.PromotionEngine().Create(b.Context(), b.project.ID, b.destination, false)
	testutil.FailErr(b.T, "queue the save", err)
}

func TestSaveCanceledBeforeItsTurnStaysCanceled(t *testing.T) {
	b := newBusyProject(t)
	b.queueSave()
	promotion := b.srv.Admin.Project.Promotion
	reads := 0
	promotion.Registry = readHookRegistry{Registry: promotion.Registry, after: func() error {
		if reads++; reads == 1 {
			b.cancelSave()
		}
		return nil
	}}
	promotion.TryRunPromotion(t.Context(), b.project.ID)
	b.requireNotSaved()
	if reads == 0 {
		t.Fatal("the save never read its project")
	}
}

func TestSaveThatCannotReadItsProjectSaysSo(t *testing.T) {
	b := newBusyProject(t)
	b.queueSave()
	promotion := b.srv.Admin.Project.Promotion
	reg := promotion.Registry
	promotion.Registry = readHookRegistry{Registry: reg, after: func() error { return os.ErrDeadlineExceeded }}
	promotion.TryRunPromotion(t.Context(), b.project.ID)
	testutil.FailErr(t, "wait for the background", b.srv.WaitForBackground(t.Context()))
	promotion.Registry = reg
	if got := b.settle(); got.Promotion == nil || got.Promotion.RecoveryCode != "store_failed" {
		t.Fatalf("project after the failed read = %#v", got.Promotion)
	}
}

// engineEndRegistry calls end with the context of the save before it is stored
// as installed.
type engineEndRegistry struct {
	project.Registry
	end func(ctx context.Context)
}

func (r engineEndRegistry) AdvancePromotion(ctx context.Context, id string, from, to project.PromotionPhase, source, manifest string, code project.PromotionRecoveryCode) (*project.Promotion, error) {
	if to == project.PromotionInstalled {
		r.end(ctx)
	}
	return r.Registry.AdvancePromotion(ctx, id, from, to, source, manifest, code)
}

// The end of the engine reaches a running save, and the next start goes on with it.
func TestEndOfTheEngineStopsARunningSave(t *testing.T) {
	b := newBusyProject(t)
	promotion := b.srv.Admin.Project.Promotion
	reg := promotion.Registry
	promotion.Registry = engineEndRegistry{Registry: reg, end: func(ctx context.Context) {
		if ctx.Done() == nil {
			t.Error("nothing can stop the save")
			return
		}
		b.srv.StopBackground(context.WithoutCancel(t.Context()))
		<-ctx.Done()
	}}
	requestPromotion(t.Context(), b.srv, b.project.ID, b.destination)
	promotion.Registry = reg
	if got := b.settle(); !got.IsDraft || got.Promotion == nil || got.Promotion.RecoveryCode != "store_failed" {
		t.Fatalf("project after the engine ended = %#v", got.Promotion)
	}
	testutil.FailErr(t, "start again", promotion.RecoverPromotions(t.Context()))
	b.requireSaved()
}
