package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
			_, err := runtime.ModelScreeningValuesForWait(ctx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "chat"})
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
	var buildLogs credentialBuildLog
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buildLogs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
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
	files.index.onScan = func(_, relative string) {
		if relative == "." {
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
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, StableIncomplete: true, Truncated: 1}
	}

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
	observed := make(chan tools.CredentialRootWait, 3)
	screen := func(id string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := securityRuntime.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
				ProjectID: "proj-1", SessionID: id,
				ObserveRootWait: func(wait tools.CredentialRootWait) { observed <- wait },
			})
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
	now.Store(epoch.Add(10 * time.Millisecond).UnixNano())
	cancelBriefing()
	if err := testutil.Receive(t, "cancel briefing admission", briefingDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("briefing admission = %v, want caller cancellation", err)
	}
	if closed := activity.next(t); closed.ActivityID != briefingLease.ActivityID || closed.Status != api.ActivityStatusDone {
		t.Fatalf("briefing closed the wrong activity: %+v", closed)
	}
	activity.none(t)
	want := tools.CredentialRootWait{RootID: "r1", Duration: 10 * time.Millisecond, Failed: true}
	if got := testutil.Receive(t, "canceled root wait observation", observed); got != want {
		t.Fatalf("root wait = %+v, want %+v", got, want)
	}
	buildLogs.assertBuildPasses(t, 0)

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
	buildLogs.assertBuildPasses(t, 1)
	want.Failed = false
	if got := testutil.Receive(t, "settled root wait observation", observed); got != want {
		t.Fatalf("root wait = %+v, want %+v", got, want)
	}
	testutil.FailErr(t, "reuse ready evidence", screen("ready")(t.Context()))
	select {
	case got := <-observed:
		t.Fatalf("ready root produced a wait record: %+v", got)
	default:
	}

	now.Add(int64(repochange.CoverageRevalidationInterval))
	testutil.FailErr(t, "reconcile expired incomplete coverage", awaitCredentials(t.Context(), files))
	assertCredentialEvidencePasses(t, files, 2)
	buildLogs.assertBuildPasses(t, 2)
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

type credentialBuildLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *credentialBuildLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *credentialBuildLog) assertBuildPasses(t *testing.T, want int) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if bytes.Contains(l.buffer.Bytes(), []byte("fixture-credential-334455")) {
		t.Fatal("credential build log contains a credential value")
	}
	count := 0
	for _, line := range bytes.Split(bytes.TrimSpace(l.buffer.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record struct {
			Phase       string `json:"phase"`
			RootID      string `json:"root_id"`
			Directories int    `json:"directories_visited"`
			Files       int    `json:"credential_files_read"`
			Full        bool   `json:"full"`
			Failed      bool   `json:"failed"`
		}
		testutil.FailErr(t, "decode credential build log", json.Unmarshal(line, &record))
		if record.Phase != "credential_build" {
			continue
		}
		count++
		if record.RootID != "r1" || record.Directories != 2 || record.Files != 1 || !record.Full || record.Failed {
			t.Fatalf("unexpected credential build: %+v", record)
		}
	}
	if count != want {
		t.Fatalf("credential build records = %d, want %d", count, want)
	}
}

func TestCredentialCoverageDeniedAcrossConsumers(t *testing.T) {
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	hidden := filepath.Join(root, "private-fixture")
	testutil.FailErr(t, "create private directory", os.Mkdir(hidden, 0700))
	testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(hidden, ".env"), []byte("TOKEN=sample-restored-3258"), 0600))
	testutil.FailErr(t, "deny fixture", os.Chmod(hidden, 0))
	t.Cleanup(func() { _ = os.Chmod(hidden, 0700) })
	if _, err := os.ReadDir(hidden); !errors.Is(err, os.ErrPermission) {
		t.Skip("test identity can read mode-zero directories")
	}
	healthy := t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	var primaryScans, healthyScans, unexpected atomic.Int32
	files.index.onScan = func(path, rel string) {
		switch {
		case rel != ".":
			unexpected.Add(1)
		case path == root:
			primaryScans.Add(1)
		case path == healthy:
			healthyScans.Add(1)
		default:
			unexpected.Add(1)
		}
	}
	assertScans := func(primary, other int32) {
		t.Helper()
		if primaryScans.Load() != primary || healthyScans.Load() != other || unexpected.Load() != 0 {
			t.Fatalf("scans primary=%d healthy=%d unexpected=%d, want %d/%d/0", primaryScans.Load(), healthyScans.Load(), unexpected.Load(), primary, other)
		}
	}
	files.index.register = noNativeCredentialRegistration
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true}
	}
	rt := &security.Runtime{CredentialFiles: files}
	registry := tools.NewDefaultRegistry()
	calls := 0
	testutil.FailErr(t, "register counter", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) { calls++; return "ok", nil }))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	invoke := func(id string) error {
		_, err := executor.Invoke(t.Context(), "wait", map[string]any{}, tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: id, ToolCallID: id, Agent: "implement"},
			Effects:  tools.InvocationEffects{CredentialFiles: files}})
		return err
	}
	for _, id := range []string{"manual", "auxiliary"} {
		_, err := rt.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: id})
		var issue *projectroot.CoverageIssue
		if !errors.As(err, &issue) || strings.Contains(err.Error(), "private-fixture") || !strings.Contains(err.Error(), "narrower") {
			t.Fatalf("coverage cause = %v", err)
		}
		if got := files.CredentialScreeningIssue("proj-1", "r1", root); got != issue.Error() {
			t.Fatalf("root status = %q, admission = %q", got, issue.Error())
		}
		if err := invoke(id); err == nil {
			t.Fatal("dependent tool admitted during incomplete coverage")
		}
	}
	assertScans(1, 0)
	if calls != 0 {
		t.Fatalf("incomplete coverage dispatched %d tools", calls)
	}
	testutil.FailErr(t, "seed healthy project", files.queries.CreateProject(t.Context(), db.CreateProjectParams{ID: "healthy", CreatedAt: "2026-01-01", LastOpenedAt: "2026-01-01"}))
	testutil.FailErr(t, "attach healthy project", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{ID: "healthy-root", ProjectID: "healthy", Path: healthy, Label: "healthy", IsPrimary: 1, AddedAt: "2026-01-01", Kind: "attached"}))
	if _, err := rt.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "healthy", SessionID: "clean"}); err != nil {
		t.Fatalf("healthy attached project affected: %v", err)
	}
	assertScans(1, 1)
	testutil.FailErr(t, "restore permission", os.Chmod(hidden, 0700))
	testutil.FailErr(t, "readmit tool", invoke("restored"))
	assertScans(2, 1)
	if calls != 1 || files.CredentialScreeningIssue("proj-1", "r1", root) != "" {
		t.Fatalf("revalidation did not clear the issue and dispatch exactly once: calls=%d", calls)
	}
	if got := files.harvest.FileValues("proj-1"); len(got) != 1 || got[0].Secret() != "sample-restored-3258" {
		t.Fatalf("restored scope omitted protected evidence")
	}
}
