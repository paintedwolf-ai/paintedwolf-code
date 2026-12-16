package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// Create one immutable matcher configuration before indexing or starting
// providers. Stream lifecycle logging may overlap setup of the next recipient.
func coverageCredentialRuntime(t *testing.T) (*credentialFiles, *security.Runtime) {
	t.Helper()
	files := credentialFilesFixture(t)
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load runtime evidence", err)
	t.Cleanup(rt.ReleaseRedactors)
	files.harvest, files.fp = rt.Harvest, rt.Fingerprinter
	return files, rt
}

func coverageModelScreen(rt *security.Runtime, ask secretmatch.AskFunc) *llm.ModelSecretScreen {
	if ask == nil {
		ask = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
			return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
		}
	}
	screen := llm.NewModelSecretScreen(rt.Matcher, ask)
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
		return rt.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
			ProjectID: projectID, SessionID: rootSessionID, ObserveRootWait: llm.CredentialRootWaitRecorder(ctx),
		})
	})
	return screen
}

func buildCoverageScreenedAnthropicProvider(
	t *testing.T,
	baseURL string,
	rt *security.Runtime,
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
	screen := coverageModelScreen(rt, ask)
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

func buildCoveragePromptLoopDeps(provider modelcall.Provider) promptloop.PromptLoopDeps {
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	return promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
		},
		Model: promptloop.ModelDeps{
			LLM: &incidentRoutingClient{provider: provider, model: "claude-opus-4-7"},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, incidentBudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					return modelcall.RequestBudget{Window: 200000, Input: 256, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}
}

type coverageChurnMode struct {
	name              string
	simulatedCoverage bool
	causal            bool
	structuralChurn   bool
}

type coveragePubSnapshot struct {
	fsContent int64
	fsStruct  int64
	observed  int64
}

type coverageWriterHandle struct {
	stop            func()
	waitStopped     func(t *testing.T)
	triggerCausal   func()
	pendingCausal   atomic.Int64
	fsContentWrites atomic.Int64
	fsStructuralOps atomic.Int64
	observedEvents  atomic.Int64
	obsNotify       chan struct{}
	errMu           sync.Mutex
	err             error
}

func (w *coverageWriterHandle) snapshot() coveragePubSnapshot {
	return coveragePubSnapshot{
		fsContent: w.fsContentWrites.Load(),
		fsStruct:  w.fsStructuralOps.Load(),
		observed:  w.observedEvents.Load(),
	}
}

func (w *coverageWriterHandle) publishAndAwaitCausal(structural bool, timeout time.Duration) bool {
	before := w.snapshot()
	w.triggerCausal()
	hangGuard := time.After(timeout)
	for {
		cur := w.snapshot()
		if cur.fsContent > before.fsContent && (!structural || cur.fsStruct > before.fsStruct) && cur.observed > before.observed {
			return true
		}
		select {
		case <-w.obsNotify:
		case <-hangGuard:
			return false
		}
	}
}

func (w *coverageWriterHandle) setErr(err error) {
	if err == nil {
		return
	}
	w.errMu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.errMu.Unlock()
}

func (w *coverageWriterHandle) checkErr(t *testing.T) {
	t.Helper()
	w.errMu.Lock()
	err := w.err
	w.errMu.Unlock()
	testutil.FailErr(t, "unrelated writer filesystem operations", err)
}

// startCoverageMovingTreeWriter continuously writes content-only edits (and
// optionally create/rename/delete of unrelated siblings) without stopping for a
// quiet interval until stop() is called after HTTP write and command execution.
// In causal mode, no periodic ticker is used; each publication is triggered
// causally from reconciliation progress through dispatch.
func startCoverageMovingTreeWriter(t *testing.T, rootDir string, mode coverageChurnMode) *coverageWriterHandle {
	t.Helper()
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	readyCh := make(chan struct{})
	causalCh := make(chan struct{}, 1)
	var readyOnce sync.Once
	h := &coverageWriterHandle{
		obsNotify: make(chan struct{}, 1),
		stop:      sync.OnceFunc(func() { close(stopCh) }),
		waitStopped: func(t *testing.T) {
			t.Helper()
			select {
			case <-doneCh:
			case <-time.After(5 * time.Second):
				t.Fatal("unrelated writer did not shut down within timeout")
			}
		},
	}
	h.triggerCausal = func() {
		if !mode.causal {
			return
		}
		h.pendingCausal.Add(1)
		select {
		case causalCh <- struct{}{}:
		default:
		}
	}
	cleanRoot := filepath.Clean(rootDir)
	unregObs := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) == cleanRoot {
			h.observedEvents.Add(1)
			select {
			case h.obsNotify <- struct{}{}:
			default:
			}
		}
	})
	t.Cleanup(unregObs)

	go func() {
		defer close(doneCh)
		step := 0
		emit := func() {
			step++
			if err := os.WriteFile(filepath.Join(rootDir, "status.md"), []byte(fmt.Sprintf("ok-%d\n", step)), 0o600); err != nil {
				h.setErr(err)
			} else {
				h.fsContentWrites.Add(1)
			}
			if mode.simulatedCoverage {
				repochange.Notify(context.Background(), repochange.Event{
					ProjectDir: rootDir,
					Kind:       repochange.WorktreeChanged,
					Source:     repochange.SourceWatcher,
					Changes:    []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}},
				})
			}
			if mode.structuralChurn {
				a := filepath.Join(rootDir, fmt.Sprintf("unrelated-%d.txt", step))
				b := filepath.Join(rootDir, fmt.Sprintf("unrelated-renamed-%d.txt", step))
				if err := os.WriteFile(a, []byte("churn"), 0o600); err != nil {
					h.setErr(err)
				} else if err := os.Rename(a, b); err != nil {
					h.setErr(err)
				} else if err := os.Remove(b); err != nil {
					h.setErr(err)
				} else {
					h.fsStructuralOps.Add(1)
					if mode.simulatedCoverage {
						repochange.Notify(context.Background(), repochange.Event{
							ProjectDir: rootDir,
							Kind:       repochange.WorktreeChanged,
							Source:     repochange.SourceWatcher,
							Changes: []repochange.WorktreeChange{
								{Path: filepath.Base(a), Kind: repochange.WorktreeChangeStructural},
								{Path: filepath.Base(b), Kind: repochange.WorktreeChangeStructural},
							},
						})
					}
				}
			}
			readyOnce.Do(func() { close(readyCh) })
		}

		emit()
		for {
			for h.pendingCausal.Load() > 0 {
				select {
				case <-stopCh:
					return
				default:
				}
				h.pendingCausal.Add(-1)
				emit()
			}
			select {
			case <-stopCh:
				return
			case <-causalCh:
			}
		}
	}()

	t.Cleanup(func() {
		h.stop()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Error("unrelated writer did not stop within cleanup bound")
		}
	})
	testutil.AwaitClosed(t, "writer started", readyCh)
	return h
}

func assertCoverageNoLogLeakage(t *testing.T, logs *incidentLogCapture, rootDir string, secrets ...string) {
	t.Helper()
	for idx, rec := range logs.records(t) {
		fullRaw, _ := json.Marshal(rec)
		fullStr := string(fullRaw)
		for _, secret := range secrets {
			if secret != "" && strings.Contains(fullStr, secret) {
				t.Fatalf("structured log record %d leaked secret", idx)
			}
		}
		if rootDir == "" {
			continue
		}
		pathStr := fullStr
		if component, _ := rec["component"].(string); component == "sandbox" {
			if msg, _ := rec["msg"].(string); msg == "process boundary selected" {
				// Preexisting confine.LogApplied emits granted roots under "roots";
				// scan a shallow copy omitting only "roots" while leaving rec intact.
				filtered := make(map[string]any, len(rec))
				for k, v := range rec {
					if k == "roots" {
						continue
					}
					filtered[k] = v
				}
				filteredRaw, _ := json.Marshal(filtered)
				pathStr = string(filteredRaw)
			}
		}
		if strings.Contains(pathStr, rootDir) {
			t.Fatalf("structured log record %d leaked root path", idx)
		}
	}
}

func runCoverageWarmReuseAndPolicyControls(
	t *testing.T,
	rt *security.Runtime,
	sess *api.Session,
	deps promptloop.PromptLoopDeps,
	coordSrvURL string,
	coordCount, utilCount, scanCalls *atomic.Int64,
	utilProvider modelcall.Provider,
	getLastBody func() string,
) {
	t.Helper()
	beforeWarmScans := scanCalls.Load()
	_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-coverage-warm", AttemptID: "att-2",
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

	denyProvider := buildCoverageScreenedAnthropicProvider(t, coordSrvURL, rt, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.Withhold}, nil
	}, true)
	beforeDeny := coordCount.Load()
	_, denyErr := denyProvider.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: "call-deny"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Denied secret synthetic-value-b-9901"}},
	})
	if !errors.Is(denyErr, llm.ErrModelRequestSecretWithheld) {
		t.Fatal("expected deny control to withhold request containing synthetic secret")
	}
	if coordCount.Load() != beforeDeny {
		t.Fatalf("denied request reached HTTP recorder: before=%d after=%d", beforeDeny, coordCount.Load())
	}

	allowProvider := buildCoverageScreenedAnthropicProvider(t, coordSrvURL, rt, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
	}, true)
	_, allowErr := allowProvider.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: "call-allow"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Allowed synthetic control synthetic-value-c-9901"}},
	})
	testutil.FailErr(t, "allow control request", allowErr)
	allowBody := getLastBody()
	if !strings.Contains(allowBody, "synthetic-value-c-9901") {
		t.Fatalf("allow control did not preserve synthetic value in serialized HTTP bytes (body_len=%d)", len(allowBody))
	}
	if strings.Contains(allowBody, `"cache_control"`) {
		t.Fatalf("cache-disabled allow request emitted cache_control (body_len=%d)", len(allowBody))
	}
}

// TestCredentialJoinedCoordinatorAndCommandUnderChurn verifies coordinator and
// command recipients under active churn using explicit churn steps, held work,
// counters and frozen recipient snapshots, with no real-time gates.
func TestCredentialJoinedCoordinatorAndCommandUnderChurn(t *testing.T) {
	modes := []coverageChurnMode{
		{name: "deterministic-content-only-churn", simulatedCoverage: true, causal: true, structuralChurn: false},
		{name: "deterministic-structural-and-content-churn", simulatedCoverage: true, causal: true, structuralChurn: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			runCoverageJoinedSubtest(t, mode)
		})
	}
}

func awaitClosedBounded(t *testing.T, label string, ch <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for %s", timeout, label)
	}
}

func assertCoverageStrictOrder(t *testing.T, label string, beforeSeq, afterSeq int64) {
	t.Helper()
	if beforeSeq <= 0 || afterSeq <= 0 || afterSeq <= beforeSeq {
		t.Fatalf("%s violated strict causal order: before_seq=%d after_seq=%d", label, beforeSeq, afterSeq)
	}
}

func awaitCoverageWriterProgress(t *testing.T, label string, writer *coverageWriterHandle, mode coverageChurnMode, beforeFS, beforeStruct, beforeObs int64) {
	t.Helper()
	if mode.causal {
		writer.triggerCausal()
	}
	testutil.WaitFor(t, label, func() bool {
		fsOK := writer.fsContentWrites.Load() > beforeFS && (!mode.structuralChurn || writer.fsStructuralOps.Load() > beforeStruct)
		obsOK := writer.observedEvents.Load() > beforeObs
		return fsOK && obsOK
	})
}

func assertCoverageFrozenOverlap(t *testing.T, label string, before, atRecipient coveragePubSnapshot, structural bool) {
	t.Helper()
	if atRecipient.fsContent <= before.fsContent || (structural && atRecipient.fsStruct <= before.fsStruct) || atRecipient.observed <= before.observed {
		t.Fatalf("%s frozen recipient snapshot did not advance past release baseline: before=%+v atRecipient=%+v", label, before, atRecipient)
	}
}

func runCoverageCoordTurnUnderChurn(
	t *testing.T,
	sess *api.Session,
	deps promptloop.PromptLoopDeps,
	writer *coverageWriterHandle,
	mode coverageChurnMode,
	atBaseline <-chan struct{},
	releaseBaseline func(),
	getFirstHTTP func() (string, int64, coveragePubSnapshot),
	getBaselineCommitSeq func() int64,
	diagState func() string,
) {
	t.Helper()
	coordDone := make(chan error, 1)
	go func() {
		_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-coverage-1", AttemptID: "att-1",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Status check with synthetic secret synthetic-value-a-9901 in prompt."}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		coordDone <- err
	}()
	awaitClosedBounded(t, "baseline scan active during coordinator admission", atBaseline, 15*time.Second)
	awaitCoverageWriterProgress(t, "writer fs edits and observed events during coordinator admission", writer, mode,
		writer.fsContentWrites.Load(), writer.fsStructuralOps.Load(), writer.observedEvents.Load())
	releaseSnap := writer.snapshot()
	releaseBaseline()
	select {
	case err := <-coordDone:
		testutil.FailErr(t, "coordinator turn under active churn", err)
	case <-time.After(30 * time.Second):
		t.Fatalf("coordinator turn under active churn (%s) did not complete within 30s (%s)", mode.name, diagState())
	}

	firstBody, httpSeq, httpPubSnap := getFirstHTTP()
	assertCoverageStrictOrder(t, "coordinator commit -> HTTP recipient", getBaselineCommitSeq(), httpSeq)
	if mode.causal {
		assertCoverageFrozenOverlap(t, "coordinator HTTP recipient", releaseSnap, httpPubSnap, mode.structuralChurn)
	}
	if strings.Contains(firstBody, "synthetic-value-a-9901") || !strings.Contains(firstBody, "Status check") || strings.Contains(firstBody, `"cache_control"`) {
		t.Fatalf("final serialized HTTP screening/cache check failed")
	}
}

func runCoverageCmdProbeUnderChurn(
	t *testing.T,
	f *programtest.Fixture,
	rootDir string,
	writer *coverageWriterHandle,
	mode coverageChurnMode,
	orderSeq *atomic.Int64,
	cmdHoldArmed, cmdHoldReleased *atomic.Bool,
	atCmdHold, cmdEnteredAwait <-chan struct{},
	releaseCmdHold func(),
	getCmdExec func() (int64, coveragePubSnapshot),
	getCmdCommitSeq func() int64,
) {
	t.Helper()
	cmdHoldArmed.Store(true)
	if mode.simulatedCoverage {
		repochange.Notify(t.Context(), repochange.Event{
			ProjectDir: rootDir, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
			Changes: []repochange.WorktreeChange{{Path: "worktrees/b", Kind: repochange.WorktreeChangeStructural}},
		})
	} else {
		testutil.FailErr(t, "trigger real structural event under worktrees/b", os.WriteFile(filepath.Join(rootDir, "worktrees", "b", "probe.txt"), []byte("probe\n"), 0o600))
	}
	awaitClosedBounded(t, "pending reconciliation active for command admission", atCmdHold, 15*time.Second)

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
		t.Fatalf("programtest command exited before CredentialFiles.Await: out=%q err=%v", res.out, res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("programtest command did not reach CredentialFiles.Await within timeout")
	}
	awaitCoverageWriterProgress(t, "writer fs edits and observed events inside command admission window", writer, mode,
		writer.fsContentWrites.Load(), writer.fsStructuralOps.Load(), writer.observedEvents.Load())
	releaseSnap := writer.snapshot()
	cmdHoldReleased.Store(true)
	releaseCmdHold()
	var res cmdResult
	select {
	case res = <-cmdDone:
	case <-time.After(30 * time.Second):
		t.Fatalf("command completion under active churn (%s) did not complete within 30s", mode.name)
	}
	cmdResultSeq := orderSeq.Add(1)
	testutil.FailErr(t, "real command dispatch under active churn", res.err)
	if !strings.Contains(res.out, "command-probe-ok") {
		t.Fatalf("missing tool result: command output = %q, want command-probe-ok", res.out)
	}
	execSeq, execPubSnap := getCmdExec()
	cCommitSeq := getCmdCommitSeq()
	assertCoverageStrictOrder(t, "command commit -> handler entry", cCommitSeq, execSeq)
	assertCoverageStrictOrder(t, "command handler entry -> result receipt", execSeq, cmdResultSeq)
	if mode.causal {
		assertCoverageFrozenOverlap(t, "command handler entry", releaseSnap, execPubSnap, mode.structuralChurn)
	}
}

func setupCoverageFixture(t *testing.T, mode coverageChurnMode) (*programtest.Fixture, string, *credentialFiles, *security.Runtime, *incidentLogCapture) {
	t.Helper()
	repochangetest.Acquire(t)
	if mode.simulatedCoverage {
		t.Cleanup(sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Millisecond)))
	}
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	logs := captureRedactedLogs(t)

	f := programtest.New(t, programtest.Options{})
	rootDir := gitrepo.CanonicalDir(f.Dir)
	buildEightDirFixture(t, rootDir)

	files, rt := coverageCredentialRuntime(t)
	testutil.FailErr(t, "attach programtest root", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r1", ProjectID: "proj-1", Path: rootDir, Label: "root", IsPrimary: 1, AddedAt: "2026-01-01T00:00:00Z", Kind: "attached",
	}))
	if mode.simulatedCoverage {
		files.index.coverage = func(p string) repochange.CredentialWatchCoverage {
			cov := repochange.CredentialCoverage(p)
			cov.Watching, cov.Registered, cov.Complete, cov.Starting = true, true, true, false
			if cov.Incarnation == 0 {
				cov.Incarnation = 106
			}
			return cov
		}
		files.index.register = func(context.Context, string) func() { return func() {} }
	}
	files.startCredentialIndex()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
		repochange.CloseRoot(rootDir)
	})
	return f, rootDir, files, rt, logs
}

func coverageDiagState(files *credentialFiles, rootDir string) string {
	cov := files.index.sampleCoverage(rootDir)
	counts := rootCounters(files, "proj-1", "r1")
	files.index.mu.Lock()
	r := files.index.roots[credentialRootKey("proj-1", "r1")]
	if r == nil {
		files.index.mu.Unlock()
		return "root=nil"
	}
	liveEp := repochange.CurrentEpochByKey(r.physicalKey)
	liveCred := repochange.CurrentCredentialEpochByKey(r.physicalKey)
	_, pendChanges, pendOK := repochange.PendingDebounceChangesByKey(r.physicalKey, r.epoch)
	s := fmt.Sprintf("ready=%v full=%v running=%v applying=%v err=%v epoch=%v live=%v credEp=%v liveCred=%v pendLen=%d credPendLen=%d debOK=%v debLen=%d cov=%+v counts=%+v",
		r.ready, r.full, r.running, r.applying, r.err, r.epoch.Value, liveEp.Value, r.credEpoch.Value, liveCred.Value,
		r.pending.len(), r.credPending.len(), pendOK, len(pendChanges), cov, counts)
	files.index.mu.Unlock()
	return s
}

func registerCoverageCommand(
	t *testing.T,
	f *programtest.Fixture,
	files *credentialFiles,
	orderSeq *atomic.Int64,
	writerPtr **coverageWriterHandle,
) (<-chan struct{}, func() (int64, coveragePubSnapshot)) {
	t.Helper()
	var cmdExecMu sync.Mutex
	var cmdExecSeq int64
	var cmdExecPubSnap coveragePubSnapshot
	testutil.FailErr(t, "register command on executor registry", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		cmdExecMu.Lock()
		if cmdExecSeq == 0 {
			cmdExecSeq = orderSeq.Add(1)
			if *writerPtr != nil {
				cmdExecPubSnap = (*writerPtr).snapshot()
			}
		}
		cmdExecMu.Unlock()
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
	return cmdEnteredAwait, func() (int64, coveragePubSnapshot) {
		cmdExecMu.Lock()
		defer cmdExecMu.Unlock()
		return cmdExecSeq, cmdExecPubSnap
	}
}

func runCoverageJoinedSubtest(t *testing.T, mode coverageChurnMode) {
	f, rootDir, files, rt, logs := setupCoverageFixture(t, mode)

	var orderSeq atomic.Int64
	var writer *coverageWriterHandle
	cmdEnteredAwait, getCmdExec := registerCoverageCommand(t, f, files, &orderSeq, &writer)

	var bodyMu sync.Mutex
	var recordedBodies []string
	var firstHTTPSeq int64
	var firstHTTPPubSnap coveragePubSnapshot
	coordSrv, coordCount := startForegroundAnthropicBodyRecorder(t, func(body string) {
		bodyMu.Lock()
		if len(recordedBodies) == 0 {
			firstHTTPSeq = orderSeq.Add(1)
			if writer != nil {
				firstHTTPPubSnap = writer.snapshot()
			}
		}
		recordedBodies = append(recordedBodies, body)
		bodyMu.Unlock()
	})
	utilSrv, utilCount := startUtilityRecorder(t, nil)
	coordProvider := buildCoverageScreenedAnthropicProvider(t, coordSrv.URL, rt, nil, true)
	utilProvider := buildCoverageScreenedAnthropicProvider(t, utilSrv.URL, rt, nil, true)

	if !mode.simulatedCoverage {
		unreg := repochange.RegisterCredentialRoot(t.Context(), rootDir)
		t.Cleanup(unreg)
		testutil.WaitFor(t, "real credential watcher bound and complete", func() bool {
			return repochange.CredentialCoverage(rootDir).Complete
		})
	}

	writer = startCoverageMovingTreeWriter(t, rootDir, mode)
	atBaseline, releaseBaselineCh := make(chan struct{}), make(chan struct{})
	releaseBaseline := sync.OnceFunc(func() { close(releaseBaselineCh) })
	t.Cleanup(releaseBaseline)
	atCmdHold, releaseCmdHoldCh := make(chan struct{}), make(chan struct{})
	releaseCmdHold := sync.OnceFunc(func() { close(releaseCmdHoldCh) })
	t.Cleanup(releaseCmdHold)

	var cmdHoldArmed, cmdHoldEntered, cmdHoldReleased atomic.Bool
	var holdBaselineOnce, holdCmdOnce sync.Once
	var scanCalls atomic.Int64
	var stepMu sync.Mutex
	var baselineCommitSeq, cmdCommitSeq int64
	var stepFailure string
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		var causalBarrierNeeded bool
		stepMu.Lock()
		if rec.SelectedScope == scopeWholeWalk && baselineCommitSeq == 0 {
			if rec.Result == observability.PhaseResultOK {
				baselineCommitSeq = orderSeq.Add(1)
				causalBarrierNeeded = mode.causal
			} else if stepFailure == "" {
				stepFailure = fmt.Sprintf("baseline step failed with result %q", rec.Result)
			}
		}
		if cmdHoldEntered.Load() && cmdHoldReleased.Load() && rec.SelectedScope == scopeDelta && cmdCommitSeq == 0 {
			if rec.Result == observability.PhaseResultOK {
				cmdCommitSeq = orderSeq.Add(1)
				causalBarrierNeeded = mode.causal
			} else if stepFailure == "" {
				stepFailure = fmt.Sprintf("command held delta step failed with result %q", rec.Result)
			}
		}
		stepMu.Unlock()
		if causalBarrierNeeded && !writer.publishAndAwaitCausal(mode.structuralChurn, 5*time.Second) {
			stepMu.Lock()
			if stepFailure == "" {
				stepFailure = "causal writer did not complete post-release publication before recipient"
			}
			stepMu.Unlock()
		}
	})
	files.index.onScan = func(_, rel string) {
		scanCalls.Add(1)
		if rel == "." {
			if mode.causal {
				writer.triggerCausal()
			}
			holdBaselineOnce.Do(func() { close(atBaseline); <-releaseBaselineCh })
		}
		if cmdHoldArmed.Load() && (rel == "worktrees/b" || rel == "worktrees/b/probe.txt") {
			if mode.causal {
				writer.triggerCausal()
			}
			holdCmdOnce.Do(func() {
				cmdHoldEntered.Store(true)
				close(atCmdHold)
				<-releaseCmdHoldCh
			})
		}
	}

	sess := &api.Session{ID: "sess-coverage-" + mode.name, ProjectID: "proj-1", WorkspacePath: rootDir, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	deps := buildCoveragePromptLoopDeps(coordProvider)

	runCoverageCoordTurnUnderChurn(t, sess, deps, writer, mode, atBaseline, releaseBaseline,
		func() (string, int64, coveragePubSnapshot) {
			bodyMu.Lock()
			defer bodyMu.Unlock()
			if len(recordedBodies) != 1 {
				t.Fatalf("recorded HTTP bodies = %d, want 1", len(recordedBodies))
			}
			return recordedBodies[0], firstHTTPSeq, firstHTTPPubSnap
		},
		func() int64 {
			stepMu.Lock()
			defer stepMu.Unlock()
			if stepFailure != "" {
				t.Fatal(stepFailure)
			}
			return baselineCommitSeq
		},
		func() string { return coverageDiagState(files, rootDir) },
	)
	runCoverageCmdProbeUnderChurn(t, f, rootDir, writer, mode, &orderSeq, &cmdHoldArmed, &cmdHoldReleased, atCmdHold, cmdEnteredAwait, releaseCmdHold,
		getCmdExec,
		func() int64 {
			stepMu.Lock()
			defer stepMu.Unlock()
			if stepFailure != "" {
				t.Fatal(stepFailure)
			}
			return cmdCommitSeq
		},
	)

	// Stop writer ONLY AFTER both HTTP write and command execution completed.
	writer.stop()
	writer.waitStopped(t)
	writer.checkErr(t)

	testutil.FailErr(t, "settle after churn", awaitCredentials(t.Context(), files))
	counters := rootCounters(files, "proj-1", "r1")
	if counters.Passes != 1 || counters.Epoch <= counters.ValidatedEpoch {
		t.Fatalf("churn(%s) counters = %+v, want passes=1 and churn committed after the baseline", mode.name, counters)
	}
	if !mode.simulatedCoverage && (counters.TotalDirectories < 8 || counters.TotalDirectories > 10 || counters.TotalCandidateOpens != 3) {
		t.Fatalf("churn(%s) real-coverage walk counts = dirs:%d cands:%d, want baseline 8 dirs (+ targeted worktrees/b probe <=10) and 3 candidate opens", mode.name, counters.TotalDirectories, counters.TotalCandidateOpens)
	}

	runCoverageWarmReuseAndPolicyControls(t, rt, sess, deps, coordSrv.URL, coordCount, utilCount, &scanCalls, utilProvider, func() string {
		bodyMu.Lock()
		defer bodyMu.Unlock()
		return recordedBodies[len(recordedBodies)-1]
	})
	assertCoverageNoLogLeakage(t, logs, rootDir, "synthetic-value-a-9901", "synthetic-value-b-9901", "synthetic-value-c-9901")
}
