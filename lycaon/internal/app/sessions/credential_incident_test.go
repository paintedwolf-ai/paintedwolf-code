package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// buildEightDirFixture creates the canonical 8-directory fixture matching evidence.md.
func buildEightDirFixture(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		dir := filepath.Join(root, "worktrees", name)
		testutil.FailErr(t, "mkdir nested checkout", os.MkdirAll(filepath.Join(dir, "deep"), 0o700))
		testutil.FailErr(t, "write git marker", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../../.git/worktrees/"+name+"\n"), 0o600))
		testutil.FailErr(t, "write synthetic candidate", os.WriteFile(filepath.Join(dir, "deep", ".env"), []byte("FIXTURE_KEY_"+strings.ToUpper(name)+"=synthetic-value-"+name+"-9901\n"), 0o600))
	}
	testutil.FailErr(t, "write status leaf", os.WriteFile(filepath.Join(root, "status.md"), []byte("ok\n"), 0o600))
}

type incidentLogCapture struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	phases []phaseHook
}

func (c *incidentLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	n, err := c.buf.Write(p)
	hooks := c.phases
	c.mu.Unlock()
	if len(hooks) > 0 {
		var rec map[string]any
		if json.Unmarshal(p, &rec) == nil && rec["msg"] == "host phase" {
			for _, h := range hooks {
				if rec["phase"] == h.phase.String() && rec["state"] == string(h.state) {
					h.fn(rec)
				}
			}
		}
	}
	return n, err
}

func (c *incidentLogCapture) records(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// Verify raw serialized JSON has no duplicate keys before decoding into a map.
		dec := json.NewDecoder(strings.NewReader(line))
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			t.Fatalf("expected JSON object in %q: %v", line, err)
		}
		seen := map[string]bool{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				t.Fatalf("read JSON key in %q: %v", line, err)
			}
			key, _ := k.(string)
			if seen[key] {
				t.Fatalf("duplicate JSON key %q in production log record: %s", key, line)
			}
			seen[key] = true
			var discard any
			if err := dec.Decode(&discard); err != nil {
				t.Fatalf("decode JSON value for %q: %v", key, err)
			}
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode slog record %q: %v", line, err)
		}
		// Ensure sensitive credential counts are never emitted in clear across build, wait, or terminal records.
		for _, secretKey := range []string{"credential_candidates", "credential_bytes", "credential_files_read"} {
			if val, exists := rec[secretKey]; exists && val != "[REDACTED]" {
				t.Fatalf("sensitive field %q emitted unredacted (%v) in record: %s", secretKey, val, line)
			}
		}
		if _, exists := rec["candidates"]; exists {
			t.Fatalf("unredacted alias field \"candidates\" emitted in log record: %s", line)
		}
		out = append(out, rec)
	}
	return out
}

func captureRedactedLogs(t *testing.T) *incidentLogCapture {
	t.Helper()
	cap := &incidentLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func startAnthropicRecorder(t *testing.T, onRequest func()) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if onRequest != nil {
			onRequest()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"type":"message_start","message":{"usage":{"input_tokens":16}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"incident recorded reply"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"message_delta","usage":{"output_tokens":6}}`,
			`data: {"type":"message_stop"}`,
			"",
		}, "\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &count
}

func startUtilityRecorder(t *testing.T, onRequest func()) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if onRequest != nil {
			onRequest()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_util","type":"message","role":"assistant","content":[{"type":"text","text":"incident Fixture Session"}],"usage":{"input_tokens":8,"output_tokens":4}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &count
}

type incidentRoutingClient struct {
	provider modelcall.Provider
	model    string
}

func (c *incidentRoutingClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	req.Model = c.model
	return c.provider.Complete(ctx, req)
}

func (c *incidentRoutingClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	req.Model = c.model
	return c.provider.Stream(ctx, req)
}

type incidentPolicyRoots struct {
	roots []projectroot.RootRef
}

func (r incidentPolicyRoots) Applies(context.Context, string, *api.Session) bool { return true }
func (r incidentPolicyRoots) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return r.roots, nil
}

type incidentBudgetFunc func(context.Context, string, modelcall.CompletionRequest) modelcall.RequestBudget

func (f incidentBudgetFunc) RequestBudget(ctx context.Context, provider string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return f(ctx, provider, req)
}

func buildScreenedAnthropicProvider(t *testing.T, baseURL string, files *credentialFiles) modelcall.Provider {
	t.Helper()
	raw := anthropic.New("anthropic", baseURL+"/v1", "test-key", []modelinfo.Entry{{
		ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
	}})
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load matcher", err)
	screen := llm.NewModelSecretScreen(matcher, nil)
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

func TestCredentialUnforcedControlAndSeparateCallIdentities(t *testing.T) {
	repochangetest.Acquire(t)
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	var stepMu sync.Mutex
	var steps []credentialStepRecord
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		stepMu.Lock()
		steps = append(steps, rec)
		stepMu.Unlock()
	})

	coordSrv, coordCount := startAnthropicRecorder(t, nil)
	utilSrv, utilCount := startUtilityRecorder(t, nil)
	coordProvider := buildScreenedAnthropicProvider(t, coordSrv.URL, files)
	utilProvider := buildScreenedAnthropicProvider(t, utilSrv.URL, files)

	sess := &api.Session{ID: "sess-unforced-1234", ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	asmEngine := &assembly.AssemblyEngine{}
	asmEngine.SetDeps(assembly.AssemblyDeps{})
	polSvc := policyindex.New(nil, incidentPolicyRoots{roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}, governance.ListIndex)
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)

	reg := toolstest.NewRegistry()
	deps := promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  reg,
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(ctx context.Context, s *api.Session, h []api.Message, f *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return asmEngine.BuildCompletionMessages(ctx, s, h, f)
			},
			PrepareAgentPolicy: func(ctx context.Context, s *api.Session, msgs []api.Message) (tools.AgentPolicyBinding, error) {
				return polSvc.PrepareBinding(ctx, s, msgs)
			},
		},
		Model: promptloop.ModelDeps{
			LLM: &incidentRoutingClient{provider: coordProvider, model: "claude-opus-4-7"},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, incidentBudgetFunc(func(_ context.Context, _ string, r modelcall.CompletionRequest) modelcall.RequestBudget {
					return modelcall.RequestBudget{Window: 200000, Input: 128, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}

	// Run concurrent unforced utility title call with its own independent call identity.
	utilDone := make(chan error, 1)
	go func() {
		utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
		_, err := utilProvider.Complete(utilCtx, modelcall.CompletionRequest{
			Model: "claude-opus-4-7",
			Debug: modelcall.RequestDebug{
				ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID,
				CallID: utilID.CallID, Purpose: "session_title",
			},
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Title this session"}},
		})
		utilDone <- err
	}()

	res, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-unforced-1", AttemptID: "attempt-unforced-1",
		History:   []api.Message{{Role: api.MessageRoleUser, Content: "Summarize status"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "unforced coordinator turn", err)
	testutil.FailErr(t, "unforced utility title call", <-utilDone)

	if coordCount.Load() != 1 || utilCount.Load() != 1 {
		t.Fatalf("recording provider counts: coord=%d util=%d, want 1, 1", coordCount.Load(), utilCount.Load())
	}
	if res.LastAssistantContent != "incident recorded reply" {
		t.Fatalf("coordinator content = %q", res.LastAssistantContent)
	}

	stepMu.Lock()
	recordedSteps := append([]credentialStepRecord(nil), steps...)
	stepMu.Unlock()
	if len(recordedSteps) == 0 {
		t.Fatal("expected at least one credential step record")
	}
	first := recordedSteps[0]
	if first.Counts.Directories != 8 || first.Counts.Candidates != 3 || first.SelectedScope != scopeWholeWalk || first.ProducerReason != reasonColdAdmit || !first.RootIncluded {
		t.Fatalf("unexpected cold step: %+v", first)
	}

	records := logs.records(t)
	var coordCallID, utilCallID string
	var sawRedactedCredCount bool
	for _, rec := range records {
		if rec["msg"] == "credential index phase" && rec["credential_files_read"] == "[REDACTED]" {
			sawRedactedCredCount = true
		}
		if rec["msg"] == "model request phase" && rec["phase"] == "preparing" {
			cid, _ := rec["call_id"].(string)
			if rec["purpose"] == "session_title" {
				utilCallID = cid
				if ps, _ := rec["parent_span_id"].(string); ps != "" {
					t.Fatalf("utility session_title inherited unexpected parent_span_id=%q", ps)
				}
			} else if rec["turn_id"] == "turn-unforced-1" {
				coordCallID = cid
			}
		}
		// Ensure no raw fixture root path leaked in any log record.
		rawLine, _ := json.Marshal(rec)
		if strings.Contains(string(rawLine), root) || strings.Contains(string(rawLine), "synthetic-value-a-9901") {
			t.Fatalf("sensitive path or secret leaked in log record: %s", string(rawLine))
		}
	}
	if coordCallID == "" || utilCallID == "" || coordCallID == utilCallID {
		t.Fatalf("expected distinct coordinator (%q) and utility (%q) call IDs", coordCallID, utilCallID)
	}
	if !sawRedactedCredCount {
		t.Fatal("expected credential_files_read to remain [REDACTED] in logs")
	}
}

func TestCredentialTwoRootScheduleAndOpeningVsResyncVsGap(t *testing.T) {
	repochangetest.Acquire(t)
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	root1 := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root1)
	root2 := t.TempDir()
	testutil.FailErr(t, "write root2 candidate", os.WriteFile(filepath.Join(root2, ".env"), []byte("ROOT2_KEY=synthetic-root2-7711\n"), 0o600))
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	// Hold root1 first walk with a causal barrier so we can attach root2 and join waiters.
	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseScan) })
	t.Cleanup(releaseOnce)
	var holdOnce sync.Once
	files.index.onScan = func(rootPath, _ string) {
		if sameCredentialRootDir(rootPath, root1) {
			holdOnce.Do(func() {
				close(scanEntered)
				<-releaseScan
			})
		}
	}

	var stepMu sync.Mutex
	var steps []credentialStepRecord
	recordSteps(files.index).onRecord(func(rec credentialStepRecord) {
		stepMu.Lock()
		steps = append(steps, rec)
		stepMu.Unlock()
	})

	// Owner caller starts root1 walk.
	ownerDone := make(chan error, 1)
	go func() {
		ownerCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
			SessionID: "sess-a1", TurnID: "turn-a1", AttemptID: "att-a1",
			CallID: "call-owner-1", Role: observability.CallRoleUtility, Purpose: "session_title",
		})
		ownerDone <- files.Await(ownerCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-a1"})
	}()
	testutil.AwaitClosed(t, "root1 initial scan entered", scanEntered)

	// Attach second independent root while root1 pass is still running.
	testutil.FailErr(t, "attach root2", files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID: "r2", ProjectID: "proj-1", Path: root2, Label: "root-2", IsPrimary: 0, AddedAt: "2026-01-01T00:00:01Z", Kind: "attached",
	}))

	// Coordinator waiter joins the in-flight root1 build; its wait span says so.
	waiterDone := make(chan error, 1)
	go func() {
		waiterCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
			SessionID: "sess-a1", TurnID: "turn-a1", AttemptID: "att-a1",
			CallID: "call-coord-waiter", Role: observability.CallRoleCoordinator, Purpose: "model_turn",
		})
		waiterDone <- files.Await(waiterCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-a1"})
	}()
	logs.awaitPhase(t, "coordinator waiter joined root1 build", observability.PhaseCredentialWait, observability.PhaseStateEntered, func(rec map[string]any) bool {
		return rec["root_id"] == "r1" && rec["wait_mode"] == "waiter"
	})
	releaseOnce()

	testutil.FailErr(t, "owner await", <-ownerDone)
	testutil.FailErr(t, "waiter await", <-waiterDone)

	// Exercise real producer wiring: coverage resync through watcher registry, debounced mutation resync,
	// watcher overflow, pure opening, and real epoch gap.
	repochange.NotifyCoverageResync(t.Context(), root1)
	testutil.FailErr(t, "settle real NotifyCoverageResync", awaitCredentials(t.Context(), files))

	// Control debouncer delivery explicitly with a long window + explicit flush on restore,
	// so slow scheduling can never split the intended single or mixed burst.
	restoreMut := repochange.UseDebounce(t.Context(), 10*time.Second)
	mutDone := repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root1, []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}}, repochange.SourceMutation, repochange.CauseMutationResync)
	restoreMut()
	testutil.AwaitClosed(t, "debounced mutation resync delivered", mutDone)
	testutil.FailErr(t, "settle mutation resync", awaitCredentials(t.Context(), files))

	restoreMix := repochange.UseDebounce(t.Context(), 10*time.Second)
	repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root1, []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}}, repochange.SourceWatcher, repochange.CauseWatcherEvent)
	mixDone := repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root1, []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}}, repochange.SourceMutation, repochange.CauseMutationResync)
	restoreMix()
	testutil.AwaitClosed(t, "debounced mixed burst delivered", mixDone)
	testutil.FailErr(t, "settle mixed burst", awaitCredentials(t.Context(), files))

	// Exercise an opening-caused resync, watcher overflow, and a real epoch gap.
	injectDot := func(cause repochange.ProducerCause, gap bool) {
		ev := repochange.Event{
			ProjectDir: root1, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
			ProducerCause: cause,
			Changes:       []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
		}
		if gap {
			publishAheadOfPendingChange(t, ev)
		} else {
			repochangetest.Publish(t, ev)
		}
		testutil.FailErr(t, "settle injected "+string(cause), awaitCredentials(t.Context(), files))
	}
	injectDot(repochange.CauseOpeningBind, false)
	injectDot(repochange.CauseWatcherOverflow, false)
	injectDot(repochange.CauseWatcherEvent, true)

	stepMu.Lock()
	recorded := append([]credentialStepRecord(nil), steps...)
	stepMu.Unlock()

	reasons := map[credentialProducerReason]bool{}
	var r1Steps, r2Steps int
	for _, rec := range recorded {
		reasons[rec.ProducerReason] = true
		switch rec.RootID {
		case "r1":
			r1Steps++
			if rec.RootIncluded && rec.SelectedScope != scopeWholeWalk {
				t.Fatalf("dot/root step reported selected_scope=%q, want whole_walk", rec.SelectedScope)
			}
		case "r2":
			r2Steps++
		}
	}
	if r1Steps < 6 || r2Steps < 1 {
		t.Fatalf("expected separate root1 (%d) and root2 (%d) steps", r1Steps, r2Steps)
	}
	for _, want := range []credentialProducerReason{
		reasonColdAdmit,
		reasonOpeningBind,
		reasonCoverageResync,
		reasonMutationResync,
		reasonWatcherOverflow,
		reasonEpochGap,
		reasonMixed,
	} {
		if !reasons[want] {
			t.Fatalf("missing expected producer_reason %q in recorded reasons: %v", want, reasons)
		}
	}

	// Verify owner vs waiter split was logged for credential_wait.
	var sawWaiter bool
	for _, rec := range logs.records(t) {
		if rec["msg"] == "host phase" && rec["phase"] == "credential_wait" && rec["call_id"] == "call-coord-waiter" && rec["wait_mode"] == "waiter" {
			sawWaiter = true
		}
	}
	if !sawWaiter {
		t.Fatal("expected coordinator waiter to log wait_mode=waiter on credential_wait")
	}
}

type incidentHoldingScopeProvider struct {
	onCatalog func()
}

func (p incidentHoldingScopeProvider) Catalog(_ context.Context, root string) *sourcescope.Scope {
	if p.onCatalog != nil {
		p.onCatalog()
	}
	return sourcescope.New(root, sourcescope.Options{})
}

type incidentHoldOutcome struct {
	name         string
	blockedCoord bool
}

func runIncidentDependencyHoldCase(t *testing.T, name, holdKind string, wantBlocked bool) incidentHoldOutcome {
	t.Helper()
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	files.startCredentialIndex()
	defer func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) }()

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var once sync.Once
	triggerHold := func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}

	if holdKind == "credential_capture" {
		files.index.onScan = func(_, _ string) { triggerHold() }
	}

	coordReached := make(chan struct{})
	var coordReachedOnce sync.Once
	coordSrv, coordCount := startAnthropicRecorder(t, func() { coordReachedOnce.Do(func() { close(coordReached) }) })
	utilSrv, _ := startUtilityRecorder(t, func() {
		if holdKind == "title_utility" {
			triggerHold()
		}
	})
	coordProvider := buildScreenedAnthropicProvider(t, coordSrv.URL, files)
	utilProvider := buildScreenedAnthropicProvider(t, utilSrv.URL, files)

	sess := &api.Session{ID: "sess-hold-" + name, ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild}
	listIndex := governance.ListIndex
	if holdKind == "policy_metadata" {
		listIndex = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
			triggerHold()
			return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
		}
	}
	polSvc := policyindex.New(nil, incidentPolicyRoots{roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}, listIndex)
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)

	// Real production source catalog inventory on the same project root.
	catalog := sourcecatalog.New()
	t.Cleanup(func() { _ = catalog.Drain(context.Background()) })
	invErrCh := make(chan error, 1)
	if holdKind == "source_inventory" {
		releaseScopes := catalog.SetScopes(incidentHoldingScopeProvider{onCatalog: triggerHold})
		t.Cleanup(func() { _ = releaseScopes(context.Background()) })
		go func() {
			_, invErr := catalog.Snapshot(t.Context(), "proj-1", []sourcecatalog.Root{{ID: "r1", Path: root}})
			invErrCh <- invErr
		}()
		testutil.AwaitClosed(t, "source_inventory real catalog snapshot hold entered", entered)
	} else {
		invErrCh <- nil
	}

	utilErrCh := make(chan error, 1)
	if holdKind == "title_utility" {
		go func() {
			utilCtx, utilID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
			_, uErr := utilProvider.Complete(utilCtx, modelcall.CompletionRequest{
				Model:    "claude-opus-4-7",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: utilID.CallID, Purpose: "session_title"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Title"}},
			})
			utilErrCh <- uErr
		}()
		testutil.AwaitClosed(t, "title_utility transport hold entered", entered)
	} else {
		utilErrCh <- nil
	}

	reg := toolstest.NewRegistry()
	deps := promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Tools:  reg,
			Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: func(ctx context.Context, s *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				_ = catalog.Current(ctx, "proj-1", []sourcecatalog.Root{{ID: "r1", Path: root}})
				if holdKind == "policy_metadata" {
					polSvc.Warm(ctx, s)
				}
				return h, nil
			},
			PrepareAgentPolicy: func(ctx context.Context, s *api.Session, msgs []api.Message) (tools.AgentPolicyBinding, error) {
				return polSvc.PrepareBinding(ctx, s, msgs)
			},
		},
		Model: promptloop.ModelDeps{
			LLM: &incidentRoutingClient{provider: coordProvider, model: "claude-opus-4-7"},
			FitRequest: func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
				return histSvc.FitRequest(ctx, s, h, req, incidentBudgetFunc(func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.RequestBudget {
					if holdKind == "history_fit" {
						triggerHold()
					}
					return modelcall.RequestBudget{Window: 200000, Input: 128, Output: 1024, Headroom: 512}
				}), nil)
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}

	turnDone := make(chan error, 1)
	go func() {
		_, err := promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-" + name, AttemptID: "att-" + name,
			History:   []api.Message{{Role: api.MessageRoleUser, Content: "Check hold"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		turnDone <- err
	}()

	testutil.AwaitClosed(t, name+" hold entered", entered)

	var blocked bool
	if wantBlocked {
		if coordCount.Load() != 0 {
			t.Fatalf("hold %s dispatched to transport (%d) before hold release", name, coordCount.Load())
		}
		select {
		case <-coordReached:
			blocked = false
		default:
			blocked = true
		}
	} else {
		// A hold the coordinator does not depend on must let it dispatch.
		testutil.AwaitClosed(t, name+" coordinator dispatched while held", coordReached)
		if coordCount.Load() != 1 {
			t.Fatalf("hold %s coordinator dispatch count = %d while held, want 1", name, coordCount.Load())
		}
	}
	releaseOnce()
	testutil.FailErr(t, name+" turn", <-turnDone)
	testutil.FailErr(t, name+" background inventory", <-invErrCh)
	testutil.FailErr(t, name+" title utility", <-utilErrCh)
	if coordCount.Load() != 1 {
		t.Fatalf("hold %s final coordinator dispatch count = %d, want 1", name, coordCount.Load())
	}
	return incidentHoldOutcome{name: name, blockedCoord: blocked}
}

func assertIncidentCanceledCredentialWait(t *testing.T) {
	t.Helper()
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var holdOnce sync.Once
	files.index.onScan = func(_, _ string) {
		holdOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	defer close(release)

	waitCtx, cancelWait := context.WithCancel(observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "sess-cancel", TurnID: "turn-cancel", AttemptID: "att-cancel",
		CallID: "call-cancel-1", Role: observability.CallRoleCoordinator, Purpose: "model_turn",
	}))
	errCh := make(chan error, 1)
	go func() {
		errCh <- files.Await(waitCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "sess-cancel"})
	}()
	testutil.AwaitClosed(t, "cancelable scan entered", entered)
	cancelWait()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Await err = %v, want context.Canceled", err)
	}
	var sawCanceled bool
	for _, rec := range logs.records(t) {
		if rec["msg"] == "host phase" && rec["phase"] == "credential_wait" && rec["call_id"] == "call-cancel-1" && rec["state"] == string(observability.PhaseStateCanceled) && rec["result"] == string(observability.PhaseResultCanceled) {
			sawCanceled = true
		}
	}
	if !sawCanceled {
		t.Fatal("expected terminal canceled record on canceled credential_wait")
	}
}

func TestCredentialCoordinatorDependencyHolds(t *testing.T) {
	repochangetest.Acquire(t)

	var outcomes []incidentHoldOutcome
	for _, tc := range []struct {
		name        string
		wantBlocked bool
	}{
		{"source_inventory", false},
		{"title_utility", false},
		{"policy_metadata", true},
		{"credential_capture", true},
		{"history_fit", true},
	} {
		out := runIncidentDependencyHoldCase(t, tc.name, tc.name, tc.wantBlocked)
		outcomes = append(outcomes, out)
		if out.blockedCoord != tc.wantBlocked {
			t.Fatalf("hold %s blockedCoord=%v, want %v", tc.name, out.blockedCoord, tc.wantBlocked)
		}
	}
	if len(outcomes) != 5 {
		t.Fatalf("outcomes=%d, want 5", len(outcomes))
	}
	assertIncidentCanceledCredentialWait(t)
}

// Hold a watcher publication until the next generation reaches the consumer.
func publishAheadOfPendingChange(t *testing.T, ev repochange.Event) {
	t.Helper()
	restore := repochange.UseDebounce(t.Context(), time.Hour)
	key := repochange.PhysicalKey(ev.ProjectDir)
	prior := repochange.CurrentEpochByKey(key)
	done := repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), ev.ProjectDir, []repochange.WorktreeChange{{Path: "status.md", Kind: repochange.WorktreeChangeContent}}, repochange.SourceWatcher, repochange.CauseWatcherEvent)
	func() {
		defer restore()
		if done == nil || repochange.PublicationAfterByKey(key, prior) != done {
			t.Fatal("watcher did not reserve the next generation")
		}
		delivered := repochangetest.Publish(t, ev)
		if delivered.WorktreeEpoch != prior.Value+2 || repochange.PublicationAfterByKey(key, prior) != done {
			t.Fatal("publication did not overtake the pending watcher change")
		}
	}()
	testutil.AwaitClosed(t, "pending change delivered", done)
}
