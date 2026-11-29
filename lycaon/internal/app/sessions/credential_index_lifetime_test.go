package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCredentialEvidenceWaitersCancelWithoutReleasingActiveCapture(t *testing.T) {
	files := credentialFilesFixture(t)
	attachCredentialRoot(t, files)
	_, finish, err := files.index.work.Begin(t.Context())
	testutil.FailErr(t, "hold evidence capture", err)
	defer finish()
	release, err := files.index.access.Acquire(t.Context(), credentialRootKey("proj-1", "r1"))
	testutil.FailErr(t, "hold root access", err)
	defer release()
	_, err = files.index.admit(t.Context(), "proj-1")
	testutil.FailErr(t, "admit root", err)
	runtime := &security.Runtime{CredentialFiles: files}
	for _, operation := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"provider", func(ctx context.Context) error {
			_, err := runtime.ModelScreeningValues(ctx, "proj-1", "chat")
			return err
		}},
		{"tool", func(ctx context.Context) error { return awaitCredentials(ctx, files) }},
		{"deletion", func(ctx context.Context) error { return files.ForgetProject(ctx, "proj-1") }},
	} {
		t.Run(operation.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- operation.run(ctx) }()
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled evidence admission = %v", err)
				}
			case <-t.Context().Done():
				t.Fatal("canceled admission waited for the active capture")
			}
		})
	}
	// Cancellation must not release or retire another operation's accounting.
	files.index.work.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := files.index.work.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("active capture disappeared from the drain: %v", err)
	}
}

func TestCredentialIndexShutdownCancelsAndDrainsAdmittedWork(t *testing.T) {
	files := credentialFilesFixture(t)
	ctx, finish, err := files.index.work.Begin(t.Context())
	testutil.FailErr(t, "admit capture", err)
	result := make(chan error, 1)
	go func() { result <- files.closeCredentialIndex(t.Context()) }()
	select {
	case <-ctx.Done():
	case <-t.Context().Done():
		t.Fatal("shutdown did not cancel the capture")
	}
	select {
	case err := <-result:
		t.Fatalf("shutdown returned before the capture drained: %v", err)
	default:
	}
	finish()
	select {
	case err := <-result:
		testutil.FailErr(t, "drain index", err)
	case <-t.Context().Done():
		t.Fatal("shutdown did not finish after the capture drained")
	}
	if err := awaitCredentials(t.Context(), files); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped index admitted project work: %v", err)
	}
}

func TestCredentialEvidenceConsumersShareOneBuildAcrossCallerCancellation(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	subdir := filepath.Join(root, "sub")
	testutil.FailErr(t, "create credential directory", os.Mkdir(subdir, 0o700))
	testutil.FailErr(t, "create synthetic credential", os.WriteFile(filepath.Join(subdir, ".env"), []byte("API_TOKEN=fixture-credential-334455"), 0o600))
	t.Cleanup(func() { testutil.FailErr(t, "close evidence index", files.closeCredentialIndex(context.Background())) })

	atDirectory, resumeBuild := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resumeBuild) })
	t.Cleanup(release)
	var holdOnce sync.Once
	files.index.onDir = func(_, relative string) {
		if relative == "sub" {
			holdOnce.Do(func() {
				close(atDirectory)
				<-resumeBuild
			})
		}
	}
	var now atomic.Int64
	epoch := time.Unix(1700000000, 0)
	now.Store(epoch.UnixNano())
	files.index.now = func() time.Time { return time.Unix(0, now.Load()) }
	files.index.coverage = func(string) repochange.WatchCoverage { return repochange.WatchCoverage{Watching: true} }

	armed := make(chan chan time.Time, 8)
	files.index.after = func(time.Duration) <-chan time.Time {
		tick := make(chan time.Time, 1)
		armed <- tick
		return tick
	}
	activity := &recordedActivity{events: make(chan api.ActivityEvent, 8)}
	files.index.events = activity
	securityRuntime := &security.Runtime{CredentialFiles: files}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register tool admission probe", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "settled", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")

	startWaiter := func(ctx context.Context, run func(context.Context) error) (<-chan error, api.ActivityEvent) {
		result := make(chan error, 1)
		go func() { result <- run(ctx) }()
		testutil.Receive(t, "credential waiter arms its activity", armed) <- epoch
		opened := activity.next(t)
		if opened.Status != api.ActivityStatusActive || opened.Kind != api.ActivityKindIndexingCredentials {
			t.Fatalf("credential waiter opened %+v", opened)
		}
		testutil.Receive(t, "credential waiter resumes waiting", armed)
		return result, opened
	}
	screen := func(id string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := securityRuntime.ModelScreeningValues(ctx, "proj-1", id)
			return err
		}
	}
	modelDone, modelLease := startWaiter(t.Context(), screen("foreground"))
	testutil.AwaitClosed(t, "build reaches the credential directory", atDirectory)
	toolDone, toolLease := startWaiter(t.Context(), func(ctx context.Context) error {
		_, err := executor.Invoke(ctx, "wait", map[string]any{}, tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "tool", ToolCallID: "tool-call", Agent: "implement"},
			Effects:  tools.InvocationEffects{CredentialFiles: files},
		})
		return err
	})
	briefingCtx, cancelBriefing := context.WithCancel(t.Context())
	defer cancelBriefing()
	briefingDone, briefingLease := startWaiter(briefingCtx, screen("briefing"))
	cancelBriefing()
	if err := testutil.Receive(t, "cancel briefing admission", briefingDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("briefing admission = %v, want caller cancellation", err)
	}
	if closed := activity.next(t); closed.ActivityID != briefingLease.ActivityID || closed.Status != api.ActivityStatusDone {
		t.Fatalf("briefing closed the wrong activity: %+v", closed)
	}
	activity.none(t)

	release()
	testutil.FailErr(t, "foreground admission", testutil.Receive(t, "foreground evidence", modelDone))
	testutil.FailErr(t, "tool admission", testutil.Receive(t, "tool evidence", toolDone))
	open := map[string]bool{modelLease.ActivityID: true, toolLease.ActivityID: true}
	for range 2 {
		closed := activity.next(t)
		if !open[closed.ActivityID] || closed.Status != api.ActivityStatusDone {
			t.Fatalf("unexpected held activity closure: %+v", closed)
		}
		delete(open, closed.ActivityID)
	}
	activity.none(t)
	assertCredentialEvidencePasses(t, files, 1)

	now.Store(epoch.Add(repochange.CoverageRevalidationInterval).UnixNano())
	testutil.FailErr(t, "reconcile expired incomplete coverage", awaitCredentials(t.Context(), files))
	assertCredentialEvidencePasses(t, files, 2)
}

func assertCredentialEvidencePasses(t *testing.T, files *credentialFiles, want int) {
	t.Helper()
	files.index.mu.Lock()
	got := files.index.roots[credentialRootKey("proj-1", "r1")].passes
	files.index.mu.Unlock()
	if got != want || len(files.harvest.FileValues("proj-1")) != 1 {
		t.Fatalf("index completed %d passes with %d bindings, want %d passes and one binding", got, len(files.harvest.FileValues("proj-1")), want)
	}
}
