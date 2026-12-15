package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func buildCI06ScreenedAnthropicProvider(
	t *testing.T,
	baseURL string,
	files *credentialFiles,
	ask secretmatch.AskFunc,
	disableCache bool,
) modelcall.Provider {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "0")
	t.Setenv("LYCAON_LLM_MANUAL", "0")
	raw := anthropic.New("anthropic", baseURL+"/v1", "test-key", []modelinfo.Entry{{
		ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
	}})
	if disableCache {
		raw.WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheNone})
	}
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load matcher", err)
	// Wire the fixture's fingerprinter and harvest source after LoadMatcher so
	// exact credential-file values harvested for proj-1 are screened on outbound HTTP.
	matcher.SetFingerprinter(files.fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var values []secretmatch.HarvestedValue
		for _, value := range files.harvest.FileValues("proj-1") {
			values = append(values, secretmatch.HarvestedValue{
				Secret: value.Secret(), Name: value.Name, RuleID: value.RuleID, Source: value.Source,
			})
		}
		return values
	})
	if ask == nil {
		ask = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
			return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
		}
	}
	screen := llm.NewModelSecretScreen(matcher, ask)
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
		return rt.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
			ProjectID: projectID, SessionID: rootSessionID, ObserveRootWait: llm.CredentialRootWaitRecorder(ctx),
		})
	})
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open provider catalog", err)
	reg, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "build provider registry", err)
	reg.SetOutboundSecretScreen(screen)
	testutil.FailErr(t, "register anthropic provider", reg.Register(raw))
	p, err := reg.Get("anthropic")
	testutil.FailErr(t, "get screened anthropic provider", err)
	return p
}

// TestCI06JoinedA4A10CoordinatorAndCommandUnderChurn qualifies A4 + A10 end-to-end:
// real Anthropic HTTP recording provider, separate utility recorder, and real
// programtest command admission overlapping both the original G01 80ms moving-tree
// writer and a deterministic writer paused only after dispatch.
func TestCI06JoinedA4A10CoordinatorAndCommandUnderChurn(t *testing.T) {
	for _, mode := range []string{"80ms-cadence", "deterministic-writer"} {
		t.Run(mode, func(t *testing.T) {
			repochangetest.Acquire(t)
			t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
			logs := captureRedactedLogs(t)

			f := programtest.New(t, programtest.Options{})
			rootDir := gitrepo.CanonicalDir(f.Dir)
			buildEightDirFixture(t, rootDir)

			files := credentialFilesFixture(t)
			testutil.FailErr(t, "attach programtest root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
				ID: "r1", ProjectID: "proj-1", Path: rootDir, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
			}))
			files.index.coverage = func(p string) repochange.CredentialWatchCoverage {
				cov := repochange.CredentialCoverage(p)
				cov.Watching = true
				cov.Registered = true
				cov.Complete = true
				cov.Starting = false
				if cov.Incarnation == 0 {
					cov.Incarnation = 106
				}
				return cov
			}
			files.startCredentialIndex()
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
			})

			testutil.FailErr(t, "register command on executor registry", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				return f.Runtime.Run(ctx, "command", args, tc)
			}))

			cmdEnteredAwait := make(chan struct{})
			var cmdAwaitOnce sync.Once
			cmdFiles := &awaitingSignalCredentialFiles{
				credentialFiles: files,
				onAwait:         func() { cmdAwaitOnce.Do(func() { close(cmdEnteredAwait) }) },
			}
			prevConfigure := f.Configure
			f.Configure = func(tc *tools.ToolContext) {
				if prevConfigure != nil {
					prevConfigure(tc)
				}
				tc.Identity.ProjectID = "proj-1"
				tc.Effects.CredentialFiles = cmdFiles
			}

			var bodyMu sync.Mutex
			var recordedBodies []string
			coordSrv, coordCount := startCI04AnthropicBodyRecorder(t, func(body string) {
				bodyMu.Lock()
				recordedBodies = append(recordedBodies, body)
				bodyMu.Unlock()
			})
			utilSrv, utilCount := startUtilityRecorder(t, nil)
			coordProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, files, nil, true)
			utilProvider := buildCI06ScreenedAnthropicProvider(t, utilSrv.URL, files, nil, true)

			// Start moving-tree writer: content-only edits plus create/rename/delete of unrelated sibling files.
			stopWriter := make(chan struct{})
			stopOnce := sync.OnceFunc(func() { close(stopWriter) })
			writerReady := make(chan struct{})
			writerDone := make(chan struct{})
			pulse := make(chan chan struct{}, 8)
			var contentEvents, structuralEvents atomic.Int64
			var writerErrMu sync.Mutex
			var writerErr error
			setWriterErr := func(err error) {
				if err == nil {
					return
				}
				writerErrMu.Lock()
				if writerErr == nil {
					writerErr = err
				}
				writerErrMu.Unlock()
			}
			sendPulse := func(label string) {
				ack := make(chan struct{})
				select {
				case pulse <- ack:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out sending writer pulse", label)
				}
				select {
				case <-ack:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out waiting for writer pulse completion", label)
				}
			}
			var readyOnce sync.Once
			go func() {
				defer close(writerDone)
				step := 0
				emit := func() {
					repochange.Notify(context.Background(), repochange.Event{
						ProjectDir: rootDir,
						Kind:       repochange.WorktreeChanged,
						Source:     repochange.SourceWatcher,
						Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
					})
					contentEvents.Add(1)
					step++
					a := filepath.Join(rootDir, fmt.Sprintf("unrelated-%d.txt", step))
					b := filepath.Join(rootDir, fmt.Sprintf("unrelated-renamed-%d.txt", step))
					if err := os.WriteFile(a, []byte("churn"), 0o600); err != nil {
						setWriterErr(err)
					} else if err := os.Rename(a, b); err != nil {
						setWriterErr(err)
					} else if err := os.Remove(b); err != nil {
						setWriterErr(err)
					} else {
						repochange.Notify(context.Background(), repochange.Event{
							ProjectDir: rootDir,
							Kind:       repochange.WorktreeChanged,
							Source:     repochange.SourceWatcher,
							Changes: []repochange.WorktreeChange{
								{Path: filepath.Base(a), Kind: repochange.WorktreeChangeStructural},
								{Path: filepath.Base(b), Kind: repochange.WorktreeChangeStructural},
							},
						})
						structuralEvents.Add(1)
					}
					readyOnce.Do(func() { close(writerReady) })
				}
				if mode == "80ms-cadence" {
					ticker := time.NewTicker(80 * time.Millisecond)
					defer ticker.Stop()
					emit()
					for {
						select {
						case <-stopWriter:
							return
						case <-ticker.C:
							emit()
						}
					}
				}
				emit()
				for {
					select {
					case <-stopWriter:
						return
					case ack := <-pulse:
						emit()
						close(ack)
					}
				}
			}()
			t.Cleanup(func() {
				stopOnce()
				select {
				case <-writerDone:
				case <-time.After(5 * time.Second):
					t.Error("unrelated writer did not stop within cleanup bound")
				}
			})
			testutil.AwaitClosed(t, "writer started", writerReady)

			atBaseline, releaseBaselineCh := make(chan struct{}), make(chan struct{})
			releaseBaseline := sync.OnceFunc(func() { close(releaseBaselineCh) })
			t.Cleanup(releaseBaseline)

			atCmdHold, releaseCmdHoldCh := make(chan struct{}), make(chan struct{})
			releaseCmdHold := sync.OnceFunc(func() { close(releaseCmdHoldCh) })
			t.Cleanup(releaseCmdHold)

			var cmdHoldArmed atomic.Bool
			var holdBaselineOnce, holdCmdOnce sync.Once
			var scanCalls atomic.Int64
			files.index.onScan = func(_, rel string) {
				scanCalls.Add(1)
				if rel == "." {
					holdBaselineOnce.Do(func() {
						close(atBaseline)
						<-releaseBaselineCh
					})
				}
				if cmdHoldArmed.Load() && rel == "worktrees/b" {
					holdCmdOnce.Do(func() {
						close(atCmdHold)
						<-releaseCmdHoldCh
					})
				}
			}

			sess := &api.Session{ID: "sess-ci06-" + mode, ProjectID: "proj-1", WorkspacePath: rootDir, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
			histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
			reg := toolstest.NewRegistry()
			deps := promptloop.PromptLoopDeps{
				Context: promptloop.ContextDeps{
					Tools:  reg,
					Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
					ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
						return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
					},
					BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return h, nil
					},
				},
				Model: promptloop.ModelDeps{
					LLM: &ci01RoutingClient{provider: coordProvider, model: "claude-opus-4-7"},
					FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
						return histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
							return modelcall.RequestBudget{Window: 200000, Input: 256, Output: 1024, Headroom: 512}
						}), nil)
					},
				},
				Projection: promptloop.ProjectionDeps{
					AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
					UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
				},
			}

			// 1. Coordinator turn through real promptloop + screened Anthropic HTTP adapter under active churn.
			coordDone := make(chan error, 1)
			go func() {
				_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
					SessionID: sess.ID, Session: sess, TurnID: "turn-ci06-1", AttemptID: "att-1",
					History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Status check with synthetic secret synthetic-value-a-9901 in prompt."}},
					ProfileID: "explore_readonly",
					ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
				})
				coordDone <- err
			}()
			testutil.AwaitClosed(t, "baseline scan active during coordinator admission", atBaseline)
			beforeCoordContent := contentEvents.Load()
			beforeCoordStruct := structuralEvents.Load()
			if mode == "deterministic-writer" {
				sendPulse("coordinator admission overlap")
			} else {
				testutil.WaitFor(t, "80ms writer published during coordinator admission", func() bool {
					return contentEvents.Load() > beforeCoordContent && structuralEvents.Load() > beforeCoordStruct
				})
			}
			commitTime := time.Now()
			releaseBaseline()
			testutil.FailErr(t, "coordinator turn under active churn", testutil.Receive(t, "coordinator turn completion", coordDone))
			if elapsed := time.Since(commitTime); elapsed > 5*time.Second {
				t.Fatalf("coordinator dispatch exceeded 5s budget after final required evidence commit: %s", elapsed)
			}

			bodyMu.Lock()
			if len(recordedBodies) != 1 {
				bodyMu.Unlock()
				t.Fatalf("recorded HTTP bodies = %d, want 1", len(recordedBodies))
			}
			firstBody := recordedBodies[0]
			bodyMu.Unlock()
			if strings.Contains(firstBody, "synthetic-value-a-9901") {
				t.Fatalf("final serialized HTTP request leaked synthetic secret: %s", firstBody)
			}
			if !strings.Contains(firstBody, "Status check") {
				t.Fatalf("final serialized HTTP request missing prompt content: %s", firstBody)
			}
			if strings.Contains(firstBody, `"cache_control"`) {
				t.Fatalf("cache-disabled Anthropic request unexpectedly emitted cache_control: %s", firstBody)
			}

			// 2. Real programtest command admission overlapping active churn.
			cmdHoldArmed.Store(true)
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: rootDir,
				Kind:       repochange.WorktreeChanged,
				Source:     repochange.SourceWatcher,
				Changes:    []repochange.WorktreeChange{{Path: "worktrees/b", Kind: repochange.WorktreeChangeStructural}},
			})
			testutil.AwaitClosed(t, "pending reconciliation active for command admission", atCmdHold)

			type cmdResult struct {
				out string
				err error
			}
			cmdDone := make(chan cmdResult, 1)
			go func() {
				out, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": `printf "command-probe-ok\n"`}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
				})
				cmdDone <- cmdResult{out: out, err: err}
			}()
			select {
			case <-cmdEnteredAwait:
			case res := <-cmdDone:
				t.Fatalf("programtest command exited before reaching CredentialFiles.Await: out=%q err=%v", res.out, res.err)
			case <-time.After(5 * time.Second):
				t.Fatal("programtest command did not reach CredentialFiles.Await within timeout")
			}
			beforeCmdContent := contentEvents.Load()
			beforeCmdStruct := structuralEvents.Load()
			if mode == "deterministic-writer" {
				sendPulse("command admission overlap")
			} else {
				testutil.WaitFor(t, "80ms writer published inside command admission window", func() bool {
					return contentEvents.Load() > beforeCmdContent && structuralEvents.Load() > beforeCmdStruct
				})
			}
			cmdCommitTime := time.Now()
			releaseCmdHold()
			select {
			case res := <-cmdDone:
				testutil.FailErr(t, "real command dispatch under active churn", res.err)
				if !strings.Contains(res.out, "command-probe-ok") {
					t.Fatalf("missing tool result: command output = %q, want command-probe-ok", res.out)
				}
				if elapsed := time.Since(cmdCommitTime); elapsed > 5*time.Second {
					t.Fatalf("command dispatch exceeded 5s budget after evidence commit: %s", elapsed)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("real command did not complete within timeout after releasing admission hold")
			}

			// Stop writer ONLY AFTER both coordinator and command dispatches finished.
			stopOnce()
			select {
			case <-writerDone:
			case <-time.After(5 * time.Second):
				t.Fatal("unrelated writer did not shut down within timeout")
			}
			writerErrMu.Lock()
			wErr := writerErr
			writerErrMu.Unlock()
			testutil.FailErr(t, "unrelated writer filesystem operations", wErr)

			testutil.FailErr(t, "settle after churn", awaitCredentials(t.Context(), files))
			counters := rootCounters(files, "proj-1", "r1")
			if counters.BaselinePasses != 1 || counters.RepairPasses != 0 || counters.EpochOnlySteps == 0 {
				t.Fatalf("A4(%s) counters = %+v, want baseline=1 repair=0 epochOnly>0", mode, counters)
			}

			// 3. A10 warm reuse: second coordinator turn + separate utility call add ZERO discovery walks.
			beforeWarmScans := scanCalls.Load()
			_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, TurnID: "turn-ci06-warm", AttemptID: "att-2",
				History:   []api.Message{{ID: "u2", Role: api.MessageRoleUser, Content: "Warm unchanged follow-up"}},
				ProfileID: "explore_readonly",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
			})
			testutil.FailErr(t, "warm coordinator turn", err)

			utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
			_, err = utilProvider.Complete(utilCtx, modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: utilID.CallID, Purpose: "session_title"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Summarize title"}},
			})
			testutil.FailErr(t, "warm utility call", err)
			if got := scanCalls.Load(); got != beforeWarmScans {
				t.Fatalf("warm unchanged root added discovery walks: before=%d after=%d", beforeWarmScans, got)
			}
			if coordCount.Load() != 2 || utilCount.Load() != 1 {
				t.Fatalf("recorder counts: coord=%d util=%d, want 2 and 1", coordCount.Load(), utilCount.Load())
			}

			// 4. A10 synthetic deny (withhold) and allow (send_unchanged) controls on final serialized HTTP bytes (cache disabled).
			denyProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, files, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
				return secretmatch.Resolution{Decision: secretmatch.Withhold}, nil
			}, true)
			beforeDenyCount := coordCount.Load()
			_, denyErr := denyProvider.Complete(t.Context(), modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: "call-deny"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Denied secret synthetic-value-b-9901"}},
			})
			if denyErr == nil {
				t.Fatal("expected deny control to withhold request containing synthetic secret")
			}
			if coordCount.Load() != beforeDenyCount {
				t.Fatalf("denied request reached HTTP recorder: before=%d after=%d", beforeDenyCount, coordCount.Load())
			}

			allowProvider := buildCI06ScreenedAnthropicProvider(t, coordSrv.URL, files, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
				return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
			}, true)
			_, allowErr := allowProvider.Complete(t.Context(), modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: "call-allow"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Allowed synthetic control synthetic-value-c-9901"}},
			})
			testutil.FailErr(t, "allow control request", allowErr)
			bodyMu.Lock()
			allowBody := recordedBodies[len(recordedBodies)-1]
			bodyMu.Unlock()
			if !strings.Contains(allowBody, "synthetic-value-c-9901") {
				t.Fatalf("allow control did not preserve synthetic value in serialized HTTP bytes: %s", allowBody)
			}
			if strings.Contains(allowBody, `"cache_control"`) {
				t.Fatalf("cache-disabled allow request emitted cache_control: %s", allowBody)
			}

			// 5. Verify zero leakage of synthetic secrets or raw host paths in structured logs.
			for _, rec := range logs.records(t) {
				raw, _ := json.Marshal(rec)
				s := string(raw)
				for _, forbidden := range []string{"synthetic-value-a-9901", "synthetic-value-b-9901", "synthetic-value-c-9901", rootDir} {
					if strings.Contains(s, forbidden) {
						t.Fatalf("structured log leaked %q: %s", forbidden, s)
					}
				}
			}
		})
	}
}

// TestCI06A2A4DuplicateNotificationsVsGenuineLossControl compares >=75 covered
// duplicate notifications under churn (0 extra walks) against >=75 genuine loss
// notifications (stops after 2 invalidated repairs without dispatch or restart).
func TestCI06A2A4DuplicateNotificationsVsGenuineLossControl(t *testing.T) {
	t.Run("75-covered-duplicates-zero-extra-walks", func(t *testing.T) {
		files, root, _ := startCI02Fixture(t)
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
		buildEightDirFixture(t, root)

		var scanCalls atomic.Int64
		files.index.onScan = func(_, _ string) {
			scanCalls.Add(1)
		}

		testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))
		testutil.WaitFor(t, "credential watcher complete", func() bool { return repochange.CredentialCoverage(root).Complete })
		afterBaselineScans := scanCalls.Load()
		beforeCounters := rootCounters(files, "proj-1", "r1")
		if beforeCounters.BaselinePasses != 1 || beforeCounters.RepairPasses != 0 {
			t.Fatalf("initial counters = %+v, want baseline=1 repair=0", beforeCounters)
		}

		// Deliver 80 covered notifications: pure opening resyncs + content-only churn across producers.
		producers := []repochange.Source{repochange.SourceWatcher, repochange.SourceMutation, repochange.SourceGitHost}
		for i := range 80 {
			if i%2 == 0 {
				repochange.NotifyCoverageResync(t.Context(), root)
			} else {
				repochange.Notify(t.Context(), repochange.Event{
					ProjectDir: root,
					Kind:       repochange.WorktreeChanged,
					Source:     producers[i%len(producers)],
					Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
				})
			}
		}

		testutil.FailErr(t, "await after 80 covered duplicate notifications", awaitCredentials(t.Context(), files))
		if got := scanCalls.Load(); got != afterBaselineScans {
			t.Fatalf("covered duplicate notifications caused extra walks: before=%d after=%d", afterBaselineScans, got)
		}
		afterCounters := rootCounters(files, "proj-1", "r1")
		if afterCounters.BaselinePasses != 1 || afterCounters.RepairPasses != 0 || afterCounters.EpochOnlySteps == 0 {
			t.Fatalf("counters after 80 covered duplicates = %+v, want baseline=1 repair=0 epochOnly>0", afterCounters)
		}
	})

	t.Run("75-genuine-loss-stops-after-2-repairs", func(t *testing.T) {
		repochangetest.Acquire(t)
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

		files := credentialFilesFixture(t)
		root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
		buildEightDirFixture(t, root)

		var lossEpoch atomic.Uint64
		var incarnation atomic.Uint64
		incarnation.Store(201)
		var injectLoss atomic.Bool
		files.index.coverage = func(string) repochange.CredentialWatchCoverage {
			return repochange.CredentialWatchCoverage{
				Watching:    true,
				Registered:  true,
				Complete:    true,
				Incarnation: incarnation.Load(),
				LossEpoch:   lossEpoch.Load(),
			}
		}
		files.startCredentialIndex()
		t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

		testutil.FailErr(t, "initial cold await", awaitCredentials(t.Context(), files))

		// Inject genuine loss on every full scan and send 80 genuine loss notifications.
		injectLoss.Store(true)
		var invalidatedWalks atomic.Int64
		files.index.onScan = func(_, rel string) {
			if rel == "." && injectLoss.Load() {
				invalidatedWalks.Add(1)
				lossEpoch.Add(1)
			}
		}
		lossEpoch.Add(1)
		for range 80 {
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root,
				Kind:       repochange.WorktreeChanged,
				Source:     repochange.SourceWatcher,
				Changes:    []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
			})
		}

		err := awaitCredentials(t.Context(), files)
		if !isCoverageFailure(err) {
			t.Fatalf("await after genuine loss = %v, want coverage failure", err)
		}
		if got := invalidatedWalks.Load(); got != maxInvalidatedRepairs {
			t.Fatalf("invalidated repair walks after genuine loss = %d, want %d", got, maxInvalidatedRepairs)
		}
		files.index.mu.Lock()
		gotInvalidated := files.index.roots[credentialRootKey("proj-1", "r1")].covState.invalidatedRepairs
		files.index.mu.Unlock()
		if gotInvalidated != maxInvalidatedRepairs {
			t.Fatalf("root invalidatedRepairs = %d, want %d", gotInvalidated, maxInvalidatedRepairs)
		}

		// Subsequent admission while coverage remains degraded must NOT auto-restart repair.
		err2 := awaitCredentials(t.Context(), files)
		if !isCoverageFailure(err2) {
			t.Fatalf("second await while degraded = %v, want coverage failure", err2)
		}
		if got := invalidatedWalks.Load(); got != maxInvalidatedRepairs {
			t.Fatalf("degraded retry auto-restarted repair: walks=%d, want %d", got, maxInvalidatedRepairs)
		}

		// Restoring coverage (new incarnation, no ongoing loss) recovers cleanly.
		injectLoss.Store(false)
		incarnation.Add(1)
		testutil.FailErr(t, "recovery await after coverage restored", awaitCredentials(t.Context(), files))
	})
}

// TestCI06A11NonrecursiveSharedWatchCapExhaustion verifies the shared 4,096
// watch registration budget across two attached roots on nonrecursive Linux
// hosts: explicit incomplete status, zero false proof, and full validation at
// expiry. Skips explicitly on recursive watch platforms (e.g., Darwin).
func TestCI06A11NonrecursiveSharedWatchCapExhaustion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("nonrecursive 4,096 shared watch registration cap applies to Linux hosts; %s uses recursive watches", runtime.GOOS)
	}
	repochangetest.Acquire(t)
	t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))

	files := credentialFilesFixture(t)
	root1 := gitrepo.CanonicalDir(t.TempDir())
	root2 := gitrepo.CanonicalDir(t.TempDir())
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root1 dir", os.MkdirAll(filepath.Join(root1, fmt.Sprintf("d%04d", i)), 0o700))
	}
	for i := range 2200 {
		testutil.FailErr(t, "mkdir root2 dir", os.MkdirAll(filepath.Join(root2, fmt.Sprintf("d%04d", i)), 0o700))
	}
	testutil.FailErr(t, "attach root1", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: root1, Label: "root1", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	testutil.FailErr(t, "attach root2", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: root2, Label: "root2", IsPrimary: 0, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	files.index.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	testutil.FailErr(t, "initial cold await across two roots", awaitCredentials(t.Context(), files))

	cov1 := repochange.CredentialCoverage(root1)
	cov2 := repochange.CredentialCoverage(root2)
	if cov1.Complete && cov2.Complete {
		t.Fatalf("expected shared 4,096 watch budget exhaustion across 4,400 dirs; got cov1=%+v cov2=%+v", cov1, cov2)
	}
	incompleteRoot, incompleteID := root2, "r2"
	if !cov1.Complete {
		incompleteRoot, incompleteID = root1, "r1"
	}
	cov := repochange.CredentialCoverage(incompleteRoot)
	if cov.Complete || !cov.StableIncomplete {
		t.Fatalf("exhausted root coverage = %+v, want Complete=false StableIncomplete=true", cov)
	}

	// Zero false proof: pure opening resync on an incomplete root must NOT be suppressed.
	beforePasses := rootPasses(t, files, "proj-1", incompleteID)
	repochange.NotifyCoverageResync(t.Context(), incompleteRoot)
	testutil.FailErr(t, "await after resync on incomplete root", awaitCredentials(t.Context(), files))
	afterResyncPasses := rootPasses(t, files, "proj-1", incompleteID)
	if afterResyncPasses <= beforePasses {
		t.Fatalf("incomplete root suppressed resync (false proof): before=%d after=%d", beforePasses, afterResyncPasses)
	}

	// Before 15-minute expiry, warm admission reuses validated state without extra full walk.
	nowMu.Lock()
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "warm await before revalidation expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got != afterResyncPasses {
		t.Fatalf("revalidated before expiry: got=%d want=%d", got, afterResyncPasses)
	}

	// At 15-minute expiry, full validation runs.
	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	testutil.FailErr(t, "full revalidation at expiry", awaitCredentials(t.Context(), files))
	if got := rootPasses(t, files, "proj-1", incompleteID); got <= afterResyncPasses {
		t.Fatalf("did not run full validation at expiry: before=%d after=%d", afterResyncPasses, got)
	}
}
