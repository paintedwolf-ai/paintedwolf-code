package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type replayCommandGate struct {
	seen    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*replayCommandGate) CommitDeliveredSource(context.Context, string, evidence.DeliveredSourceObservation) (string, error) {
	return "replay-source", nil
}

func (g *replayCommandGate) hold(ctx context.Context) {
	g.once.Do(func() {
		close(g.seen)
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	})
}

type replayRecordingProvider struct {
	sent chan modelcall.CompletionRequest
}

func (*replayRecordingProvider) ID() string { return "replay-recording" }
func (*replayRecordingProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "replay-model"}}
}
func (*replayRecordingProvider) Profile() providerprofile.Profile { return providerprofile.Profile{} }
func (p *replayRecordingProvider) Complete(_ context.Context, request modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.sent <- request
	return &modelcall.Completion{Content: "recorded"}, nil
}
func (*replayRecordingProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, errors.New("streaming is outside this replay")
}

func TestForegroundDispatchScreensRotatedCredentialDuringCommandPublication(t *testing.T) {
	for _, reportFirst := range []bool{true, false} {
		name := "evidence_first"
		if reportFirst {
			name = "report_first"
		}
		t.Run(name, func(t *testing.T) {
			repochangetest.Acquire(t)
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
			h := newTerminalWaitHarness(t)
			files := credentialFilesFixture(t)
			root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
			sibling := replaySiblingCheckout(t, root)
			gate := &replayCommandGate{seen: make(chan struct{}), release: make(chan struct{})}
			releaseCommand := sync.OnceFunc(func() { close(gate.release) })
			t.Cleanup(releaseCommand)

			commandCtx, stopCommand := context.WithCancel(t.Context())
			defer stopCommand()
			handle := promoteReplayCommand(t, commandCtx, h, root, sibling, gate)
			_ = h.runAgentToolTurn(t.Context(), api.ToolCall{ID: "replay-wait", Name: "wait", Args: map[string]any{
				"until_complete": true, "conditions": []any{map[string]any{"kind": "process_done", "handles": []any{handle}}},
			}})
			leases, err := h.waitStore.Active(t.Context())
			testutil.FailErr(t, "read parked command lease", err)
			if len(leases) != 1 {
				t.Fatalf("command parked %d wait leases, want one", len(leases))
			}

			const rotated = "fixture-rotated-credential-8833"
			started, releaseEvidence := holdReplayCredentialRotation(t, files, root, rotated)
			var withhold atomic.Bool
			atAdmission := make(chan struct{})
			provider, sent := replayProvider(t, files, atAdmission, &withhold)
			req := modelcall.CompletionRequest{
				Model:    "replay-model",
				Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: h.sess.ID, RootSessionID: h.sess.ID, CallID: "replay-foreground"},
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Read the status. Token: " + rotated}},
			}
			foreground := make(chan error, 1)
			go func() {
				_, err := provider.Complete(t.Context(), req)
				foreground <- err
			}()
			testutil.AwaitClosed(t, "fresh credential scan reached its barrier", started)
			testutil.AwaitClosed(t, "foreground waits for credential evidence", atAdmission)
			assertReplayProviderIdle(t, sent)

			publish := func() {
				releaseCommand()
				completion := testutil.Receive(t, "promoted command completion", h.completions)
				if completion.Handle != handle {
					t.Fatalf("completed handle = %q, want %q", completion.Handle, handle)
				}
				h.procCtrl.HandleCommandCompletion(t.Context(), completion)
				delivery := testutil.Receive(t, "deliver parked wait", h.resumeDone)
				h.loop.Turns.WaitForAsyncTurns(t.Context())
				if delivery.Outcome != "satisfied" || !strings.Contains(delivery.Report, "ProbeToken") {
					t.Fatal("wait did not deliver terminal command output")
				}
			}
			if reportFirst {
				publish()
				assertReplayProviderIdle(t, sent)
				releaseEvidence()
			} else {
				releaseEvidence()
			}
			testutil.FailErr(t, "send screened foreground request", testutil.Receive(t, "foreground completion", foreground))
			sentRequest := testutil.Receive(t, "record outbound request", sent)
			var retainedOrdinaryText bool
			for _, message := range sentRequest.Messages {
				retainedOrdinaryText = retainedOrdinaryText || strings.Contains(message.Content, "Read the status.")
				if strings.Contains(message.Content, rotated) {
					t.Fatal("outbound request retained the rotated fixture credential")
				}
			}
			if !retainedOrdinaryText {
				t.Fatalf("outbound request lost ordinary content across %d messages", len(sentRequest.Messages))
			}
			if !reportFirst {
				publish()
			}
			leases, err = h.waitStore.Active(t.Context())
			testutil.FailErr(t, "read terminal subscriptions", err)
			if len(leases) != 0 || len(h.resumeDone) != 0 {
				t.Fatalf("terminal publication left %d leases and %d duplicate deliveries", len(leases), len(h.resumeDone))
			}

			withhold.Store(true)
			req.Debug.CallID = "replay-withheld"
			if _, err := provider.Complete(t.Context(), req); !errors.Is(err, llm.ErrModelRequestSecretWithheld) {
				t.Fatalf("denied foreground request = %v, want withheld", err)
			}
			assertReplayProviderIdle(t, sent)
			report, found := h.procCtrl.Report(h.sess.ID, handle)
			if !found || !strings.Contains(report, "ProbeToken") {
				t.Fatal("withholding foreground dispatch lost the retained command report")
			}
		})
	}
}

func replaySiblingCheckout(t *testing.T, root string) string {
	t.Helper()
	testutil.FailErr(t, "seed searchable source", os.WriteFile(filepath.Join(root, "scan.txt"), []byte("ProbeToken\n"), 0o600))
	runSessionGit(t, root, "init", "-q")
	runSessionGit(t, root, "add", "scan.txt")
	runSessionGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "seed")
	sibling := filepath.Join(gitrepo.CanonicalDir(t.TempDir()), "sibling")
	runSessionGit(t, root, "worktree", "add", "-q", "--detach", sibling)
	return sibling
}

func promoteReplayCommand(t *testing.T, ctx context.Context, h *terminalWaitHarness, root, sibling string, gate *replayCommandGate) string {
	t.Helper()
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: configlayout.FindModuleRoot(), Catalog: extpackstest.StockCatalog(t)})
	testutil.FailErr(t, "compose command tool", err)
	recorder := invocation.NewSQLRecorder(h.storage.DB())
	testutil.FailErr(t, "wire command tool", rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder: recorder, Blobs: blobstore.Store{Root: t.TempDir()},
		Projector: captureprojection.New(&secretmatch.Matcher{}, nil),
		Sessions:  h.storage.Sessions, Provenance: h.storage.Evidence, SourceObserver: gate, Clock: h.clock,
	}))
	rt.Commands.SetBackgroundRegistry(h.bg)
	scratch := gitrepo.CanonicalDir(t.TempDir())
	testutil.FailErr(t, "prepare command scratch", os.Mkdir(enginepaths.ProgramTempUnder(scratch), 0o700))
	args := map[string]any{"command": "grep -n -F ProbeToken scan.txt", "cwd": sibling}
	contract, _ := toolcontract.Lookup("command")
	parent, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: h.sess.ProjectID, SessionID: h.sess.ID, ToolCallID: "replay-command", ToolName: "command", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "record command admission", err)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: h.sess.ProjectID, SessionID: h.sess.ID, ToolCallID: "replay-command", Agent: "implement", UserTurn: 1},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "root", Path: root, IsPrimary: true},
				{ID: "sibling", Label: "sibling", Path: sibling},
			},
			ActiveRootID: "r1", SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
	}
	tc.Effects.Out = &tools.ToolInvocationOut{}
	tc.Effects.ReportProgress = func(api.ToolProgress) { gate.hold(ctx) }
	tc.Invocation = tools.RecordedInvocation(parent, recorder, h.sess.ProjectID, h.sess.ID, "", "replay-command", "command", parent.ArgsDigest, contract)
	tc.Host.SessionScratchDir, tc.Host.SessionOutputDir = scratch, t.TempDir()
	type callResult struct {
		raw string
		err error
	}
	done := make(chan callResult, 1)
	go func() {
		raw, err := rt.Registry.Run(ctx, "command", args, tc)
		done <- callResult{raw, err}
	}()
	select {
	case <-gate.seen:
	case early := <-done:
		t.Fatalf("command settled before live activity: %s, %v", early.raw, early.err)
	case <-t.Context().Done():
		t.Fatal("command did not reach live activity")
	}
	testutil.WaitFor(t, "command inline wait clock armed", func() bool { return h.clock.Pending() > 0 })
	h.clock.Advance(toolcontract.ProgramInlineWait)
	running := testutil.Receive(t, "command promotion", done)
	testutil.FailErr(t, "promote command", running.err)
	var outcome command.RunningProgramResult
	testutil.FailErr(t, "decode promoted command", json.Unmarshal([]byte(running.raw), &outcome))
	if outcome.State != "running" || outcome.Handle == "" {
		t.Fatalf("command did not promote: %+v", outcome)
	}
	return outcome.Handle
}

func holdReplayCredentialRotation(t *testing.T, files *credentialFiles, root, rotated string) (<-chan struct{}, func()) {
	t.Helper()
	t.Cleanup(func() {
		testutil.FailErr(t, "close replay credential index", files.closeCredentialIndex(context.Background()))
	})
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	var armed atomic.Bool
	var once sync.Once
	files.index.onScan = func(_, relative string) {
		if armed.Load() && (relative == ".env" || relative == ".") {
			once.Do(func() { close(started); <-release })
		}
	}
	path := filepath.Join(root, ".env")
	testutil.FailErr(t, "seed prior credential", os.WriteFile(path, []byte("API_TOKEN=fixture-credential-prior-2211\n"), 0o600))
	testutil.FailErr(t, "settle previous credential", awaitCredentials(t.Context(), files))
	testutil.FailErr(t, "rotate synthetic credential", os.WriteFile(path, []byte("API_TOKEN="+rotated+"\n"), 0o600))
	armed.Store(true)
	// Another caller finds the change and holds its read.
	reading := make(chan error, 1)
	go func() { reading <- awaitCredentials(t.Context(), files) }()
	t.Cleanup(func() {
		resume()
		<-reading
	})
	return started, resume
}

func replayProvider(t *testing.T, files *credentialFiles, admission chan<- struct{}, withhold *atomic.Bool) (modelcall.Provider, <-chan modelcall.CompletionRequest) {
	t.Helper()
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "create credential matcher", err)
	matcher.SetFingerprinter(files.fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var values []secretmatch.HarvestedValue
		for _, value := range files.harvest.FileValues("proj-1") {
			values = append(values, secretmatch.HarvestedValue{Secret: value.Secret(), Name: value.Name, RuleID: value.RuleID, Source: value.Source})
		}
		return values
	})
	screen := llm.NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		if withhold.Load() {
			return secretmatch.Resolution{Decision: secretmatch.Withhold, Guidance: "fixture policy"}, nil
		}
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	runtime := &security.Runtime{CredentialFiles: files}
	signalAdmission := sync.OnceFunc(func() { close(admission) })
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
		signalAdmission()
		return runtime.ModelScreeningValuesForWait(ctx, tools.CredentialWait{ProjectID: projectID, SessionID: rootSessionID})
	})
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open replay provider catalog", err)
	registry, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "compose replay provider registry", err)
	registry.SetOutboundSecretScreen(screen)
	stub := &replayRecordingProvider{sent: make(chan modelcall.CompletionRequest, 3)}
	testutil.FailErr(t, "register recording provider", registry.Register(stub))
	provider, err := registry.Get(stub.ID())
	testutil.FailErr(t, "resolve screened recording provider", err)
	return provider, stub.sent
}

func assertReplayProviderIdle(t *testing.T, sent <-chan modelcall.CompletionRequest) {
	t.Helper()
	select {
	case <-sent:
		t.Fatal("provider received a request before current credential evidence or after denial")
	default:
	}
}
