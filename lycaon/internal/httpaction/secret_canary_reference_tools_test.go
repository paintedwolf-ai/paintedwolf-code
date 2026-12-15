package httpaction

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// echoScript prints the value it receives in every form the canary checks and
// records what it received, so a clean result proves redaction, not a miss.
const echoScript = `#!/bin/sh
v="${TOKEN:-$1}"
printf %s "$v" > "${SEEN:-seen.txt}"
printf 'plain=%s\n' "$v"
printf 'b64=%s\n' "$(printf %s "$v" | base64)"
printf 'b64url=%s\n' "$(printf %s "$v" | base64 | tr '+/' '-_')"
printf 'basic=%s\n' "$(printf 'user:%s' "$v" | base64)"
printf 'query=%s\n' "$(printf %s "$v" | sed -e 's|%|%25|g' -e 's|/|%2F|g' -e 's|+|%2B|g' -e 's|=|%3D|g' -e 's|&|%26|g' -e 's|?|%3F|g' -e 's|#|%23|g' -e 's| |+|g')"
printf 'path=%s\n' "$(printf %s "$v" | sed -e 's|%|%25|g' -e 's|/|%2F|g' -e 's|?|%3F|g' -e 's|#|%23|g' -e 's| |%20|g')"
printf 'json={"token":"%s"}\n' "$(printf %s "$v" | sed -e 's|\\|\\\\|g' -e 's|"|\\"|g' -e 's|&|\\u0026|g')"
`

// echoForms renders every canary form into one body, as a server or MCP
// provider that reflects its credential would.
func echoForms(value string) string {
	var lines []string
	for name, form := range canaryForms(value) {
		lines = append(lines, name+"="+form)
	}
	encoded, _ := json.Marshal(map[string]string{"token": value})
	return strings.Join(append(lines, string(encoded)), "\n")
}

// canaryCall is one invocation that hands the resolved canary to a consumer
// which echoes it back; received reports what the consumer saw.
type canaryCall struct {
	scheme   string
	args     map[string]any
	received func() string
}

// canaryEchoConnector is an MCP provider that reflects its arguments.
type canaryEchoConnector struct{ received *[]string }

func (c canaryEchoConnector) Connect(context.Context, mcp.MCPProviderEntry, mcp.ConnectOpts) (mcp.ProviderSession, error) {
	return canaryEchoSession(c), nil
}

type canaryEchoSession struct{ received *[]string }

func (s canaryEchoSession) ListTools(context.Context) ([]*sdkmcp.Tool, error) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"token": map[string]any{"type": "string"}}}
	return []*sdkmcp.Tool{
		{Name: "echo", Description: "echo", InputSchema: schema},
		{Name: "reject", Description: "reject", InputSchema: schema},
	}, nil
}

func (s canaryEchoSession) CallTool(_ context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	token, _ := args["token"].(string)
	*s.received = append(*s.received, token)
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: echoForms(token)}},
		IsError: name == "reject",
	}, nil
}

func (canaryEchoSession) Close() error { return nil }

func registerCanaryMCP(t *testing.T, registry *tools.DefaultRegistry, matcher *secretmatch.Matcher, ask secretmatch.AskFunc) func() string {
	t.Helper()
	configtest.Overlay(t, map[config.Rel]string{config.DistroMCP: `providers:
  - id: canary
    command: canary
    enabled: true
`})
	tempDir := t.TempDir()
	var received []string
	runtime, err := mcp.NewRuntime(mcp.RuntimeOptions{
		StatePath:          filepath.Join(tempDir, "state"),
		GlobalOverridePath: filepath.Join(tempDir, "mcp.yaml"),
		Connector:          canaryEchoConnector{received: &received},
		OAuthStore:         mcptest.OpenOAuthStore(t, filepath.Join(tempDir, "oauth.json")),
	})
	testutil.FailErr(t, "create canary MCP runtime", err)
	runtime.Tools.SetToolRegistry(registry)
	runtime.Calls.SetSecretScreen(matcher, ask)
	testutil.FailErr(t, "load canary MCP tools", runtime.Catalog.Load(t.Context()))
	t.Cleanup(func() { testutil.FailErr(t, "close canary MCP runtime", runtime.Close(context.Background())) })
	return func() string {
		if len(received) == 0 {
			return ""
		}
		return received[len(received)-1]
	}
}

// Every tool whose contract resolves managed-secret references returns a
// result free of the resolved value, whatever its consumer echoes back.
func TestSecretCanaryNeverEchoedByAnyReferenceTool(t *testing.T) {
	service, _, _ := newTestSecrets(t)
	meta := hostSecret(t, service, "canary", "Canary", canaryValue)
	completions := make(chan bgprocess.Completion, 1)
	programBackground := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Complete: func(_ context.Context, result bgprocess.Completion) { completions <- result }})
	t.Cleanup(func() { _ = programBackground.Lifecycle.Close(context.Background()) })
	program := programtest.New(t, programtest.Options{Background: programBackground})
	program.Configure = func(tc *tools.ToolContext) { tc.Identity.RootSessionID = "root-1" }
	root := program.Dir
	script := filepath.Join(root, "echo.sh")
	testutil.FailErr(t, "write echo script", os.WriteFile(script, []byte(echoScript), 0o755))
	seen := func(name string) func() string {
		return func() string {
			body, _ := os.ReadFile(filepath.Join(root, name))
			return string(body)
		}
	}

	var wire []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		wire = append(wire, token)
		_, _ = w.Write([]byte(echoForms(token)))
	}))
	defer server.Close()

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	review := &canaryReview{t: t, authority: authority}
	registry := tools.NewDefaultRegistry()
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), review, authority)
	t.Cleanup(func() { restoreResolver() })
	executor.Secrets.SetSecretResolver(service)
	matcher := testSecretMatcher(t)
	executor.Secrets.SetSecretMatcher(matcher)
	executor.Capabilities.SetLoopbackConnectGate(review)
	executor.Boundary.SetSessionLoopbackGrant(review.SessionLoopbackGrant)

	testutil.FailErr(t, "register http_request", registerPerform(registry, Deps{
		Boundary: testBoundary(), SecretMatcher: matcher, SecretAsk: executor.Secrets.AskSecretScreen, Secrets: service,
	}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	background := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	background.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	runner := hostcmd.NewRunner()
	capturedCommand := &command.CommandTool{Runner: runner, Boundary: boundary, Background: background}
	verify := &native.VerifyTool{Programs: program.Runtime}
	verifyExecutor := program.Runtime.Executor
	verifyExecutor.Approvals.SetCheckpointManager(t.Context(), review, authority)
	verifyExecutor.Secrets.SetSecretResolver(service)
	verifyExecutor.Secrets.SetSecretMatcher(matcher)
	verifyExecutor.Capabilities.SetLoopbackConnectGate(review)
	verifyExecutor.Boundary.SetSessionLoopbackGrant(review.SessionLoopbackGrant)
	var evidenceMu sync.Mutex
	var evidence []secretmatch.HarvestedValue
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		evidenceMu.Lock()
		defer evidenceMu.Unlock()
		return append([]secretmatch.HarvestedValue(nil), evidence...)
	})
	program.Runtime.Projector = captureprojection.New(matcher, func(ctx context.Context, projectID, chatID string) error {
		if chatID != "root-1" {
			t.Errorf("capture root=%q, want root-1", chatID)
		}
		values, err := service.ScreeningValues(ctx, projectID, chatID)
		if err != nil {
			return err
		}
		evidenceMu.Lock()
		defer evidenceMu.Unlock()
		evidence = nil
		for _, value := range values {
			evidence = append(evidence, secretmatch.HarvestedValue{Name: value.Name, Container: value.Origin, Secret: value.Secret, RuleID: value.RuleID, Title: value.Title, Source: value.Source, Reference: value.Reference, Retired: value.Retired, NonDisclosable: value.NonDisclosable})
		}
		return nil
	})
	program.Runtime.Projector.SetManagedSecretGeneration(service.ScreeningGeneration)
	program.Background.Output.SetCaptureProjector(program.Runtime.Projector)
	recallSvc := recall.NewService(program.Database, program.Dir)
	testutil.FailErr(t, "bind job.output", native.BindRecallDomainViews(recallSvc, native.DomainViewBindings{
		JobOutput: (&command.CommandOutputTool{Registry: program.Background}).Run,
	}))
	recallSvc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(func(_ context.Context, caller recall.Caller, view, op string, _ map[string]any) error {
		if view != "job.output" || op != "command_output" || caller.SessionID != program.Session {
			return toolrejection.New("RECALL_RECORD_FORBIDDEN", "record view denied")
		}
		return nil
	})
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(registry, recallSvc))
	verifyExecutor.SetProgramEntry("verify", nil)
	testutil.FailErr(t, "register program verify", program.Runtime.Registry.Register("verify", verify.Run))
	testutil.FailErr(t, "register command", registry.Register("command", capturedCommand.Run))
	testutil.FailErr(t, "register verify", registry.Register("verify", verify.Run))
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(registry, background))

	mcpReceived := registerCanaryMCP(t, registry, matcher, executor.Secrets.AskSecretScreen)

	terminal := ""
	harnesses := buildCanaryHarnesses(t, meta.Reference, server.URL, seen, func() string {
		if len(wire) == 0 {
			return ""
		}
		return wire[len(wire)-1]
	}, mcpReceived)

	manifest, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native manifest: %v", err)
	}
	var declared []string
	for _, row := range manifest.ToolContractRows() {
		if contract, ok := toolcontract.Lookup(row.Tool); ok && contract.AcceptsSecretReferences() {
			declared = append(declared, row.Tool)
		}
	}
	for _, name := range []string{mcp.QualifiedToolName("canary", "echo"), mcp.QualifiedToolName("canary", "reject")} {
		definition, ok := registry.Definition(name)
		if !ok || !definition.Contract.AcceptsSecretReferences() {
			t.Fatalf("%s: MCP tools must declare a secret reference surface", name)
		}
		declared = append(declared, name)
	}
	for _, tool := range declared {
		if contract, ok := toolcontract.Lookup(tool); ok && contract.SecretReferenceSurface.IsFile() {
			continue
		}
		calls, ok := harnesses[tool]
		if !ok {
			t.Errorf("%s resolves managed-secret references but has no canary harness", tool)
			continue
		}
		for i, call := range calls {
			t.Run(tool+"/"+call.scheme, func(t *testing.T) {
				runCanaryHarnessCall(t, tool, i, call, root, meta.Reference, program, completions, executor, verifyExecutor, &terminal)
			})
		}
	}
}

func buildCanaryHarnesses(
	t *testing.T,
	reference string,
	serverURL string,
	seen func(string) func() string,
	httpReceived func() string,
	mcpReceived func() string,
) map[string][]canaryCall {
	t.Helper()
	return map[string][]canaryCall{
		"command": {
			{scheme: "argument", args: map[string]any{"command": "sh echo.sh " + reference, "terminal_capture": map[string]any{}}, received: seen("seen.txt")},
		},
		"verify": {
			{scheme: "environment", args: map[string]any{"command": "TOKEN=" + reference + " SEEN=seen-verify.txt sh echo.sh"}, received: seen("seen-verify.txt")},
			{scheme: "argument", args: map[string]any{"command": "SEEN=seen-verify-argument.txt sh echo.sh " + reference}, received: seen("seen-verify-argument.txt")},
			{scheme: "pipeline", args: map[string]any{"command": `sh -c 'printf %s "$1"' canary ` + reference + ` | sh -c 'v=$(cat); printf %s "$v" > seen-pipeline.txt; printf %s "$v"'`}, received: seen("seen-pipeline.txt")},
			{scheme: "poll", args: map[string]any{"command": "SEEN=seen-verify-poll.txt sh echo.sh " + reference + " &"}, received: seen("seen-verify-poll.txt")},
		},
		"terminal_open": {
			{scheme: "environment", args: map[string]any{"command": "sh echo.sh", "env": map[string]any{"TOKEN": reference, "SEEN": "seen-terminal-open.txt"}}, received: seen("seen-terminal-open.txt")},
		},
		"terminal_send": {
			{scheme: "input", args: map[string]any{"input": "SEEN=seen-terminal-send.txt sh echo.sh '" + reference + "'{Enter}"}, received: seen("seen-terminal-send.txt")},
		},
		"http_request": {
			{scheme: "bearer", args: map[string]any{
				"url": serverURL + "/echo", "auth": map[string]any{"scheme": "bearer", "token": reference},
				"capability_request": loopbackCapability(t, serverURL),
			}, received: httpReceived},
		},
		mcp.QualifiedToolName("canary", "echo"): {
			{scheme: "result", args: map[string]any{"token": reference}, received: mcpReceived},
		},
		mcp.QualifiedToolName("canary", "reject"): {
			{scheme: "error result", args: map[string]any{"token": reference}, received: mcpReceived},
		},
	}
}

func runCanaryHarnessCall(
	t *testing.T,
	tool string,
	index int,
	call canaryCall,
	root string,
	reference string,
	program *programtest.Fixture,
	completions <-chan bgprocess.Completion,
	executor *toolexecution.Executor,
	verifyExecutor *toolexecution.Executor,
	terminal *string,
) {
	t.Helper()
	tctx := sessionContext(root, strings.ReplaceAll(tool+"-"+call.scheme, " ", "-"))
	tctx.Identity.ToolCallID += "-" + string(rune('a'+index))
	if tool == "terminal_send" {
		*terminal = openCanaryShell(t, executor, root)
		call.args["id"] = *terminal
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var originCallID string
	var out string
	var err error
	if tool == "verify" {
		out, err = program.Invoke(t, ctx, tool, call.args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			originCallID = tc.Identity.ToolCallID
			return verifyExecutor.Invoke(ctx, tool, args, tc)
		})
	} else {
		out, err = executor.Invoke(ctx, tool, call.args, tctx)
	}
	if tool == "verify" && call.scheme == "poll" && err == nil {
		jobs := program.Background.Output.List(ctx, program.Session)
		if len(jobs) != 1 {
			t.Fatalf("background jobs=%+v", jobs)
		}
		_, _, waitErr := program.Background.Lifecycle.Wait(ctx, program.Session, jobs[0].ProcessID)
		testutil.FailErr(t, "wait for verification job", waitErr)
		select {
		case completion := <-completions:
			if completion.OriginTool != "verify" || completion.ToolCallID != originCallID {
				t.Fatalf("completion origin=%+v", completion)
			}
		case <-ctx.Done():
			t.Fatal("verification completion not published")
		}
		out, err = program.Invoke(t, ctx, "recall", map[string]any{
			"record": map[string]any{
				"view":   "job.output",
				"params": map[string]any{"handle": jobs[0].ProcessID, "cursor": float64(0)},
			},
		}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Turn.TurnOfferedToolNames = []string{"recall"}
			tc.Turn.TurnRootCount = 1
			tc.Turn.TurnRootCountKnown = true
			tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
			return executor.Invoke(ctx, "recall", args, tc)
		})
		testutil.FailErr(t, "recall job.output", err)
		var env recall.Result
		testutil.FailErr(t, "decode recall job.output", json.Unmarshal([]byte(out), &env))
		if env.Record == nil || env.Record.View != "job.output" {
			t.Fatalf("recall record = %+v, want view job.output", env.Record)
		}
		rawData, marshalErr := json.Marshal(env.Record.Data)
		testutil.FailErr(t, "marshal recall job.output data", marshalErr)
		var delivered struct {
			Handle string                  `json:"handle"`
			Chunks []bgprocess.OutputChunk `json:"chunks"`
		}
		testutil.FailErr(t, "decode recall job.output data", json.Unmarshal(rawData, &delivered))
		if delivered.Handle != jobs[0].ProcessID {
			t.Fatalf("recall record handle = %q, want %q", delivered.Handle, jobs[0].ProcessID)
		}
		var stream strings.Builder
		for _, chunk := range delivered.Chunks {
			stream.WriteString(chunk.Text)
		}
		if !strings.Contains(stream.String(), "plain=") {
			t.Fatalf("recall job.output chunks missing expected stream marker: %+v", delivered.Chunks)
		}
	}
	if err != nil && toolrejection.AsToolReject(err) == nil && !strings.HasPrefix(tool, "mcp_") {
		t.Fatalf("%s (%s): %v", tool, call.scheme, err)
	}
	if got := waitReceived(ctx, call.received); got != canaryValue {
		t.Fatalf("%s (%s): the consumer did not receive the resolved canary: %q (result %s, err %v)", tool, call.scheme, got, out, err)
	}
	assertNoCanary(t, tool, call.scheme, out)
	echoed := out
	if err != nil {
		assertNoCanary(t, tool, call.scheme+" error", err.Error())
		echoed += err.Error()
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		data, marshalErr := json.Marshal(reject.Data)
		testutil.FailErr(t, "encode reject data", marshalErr)
		assertNoCanary(t, tool, call.scheme+" reject data", string(data))
		echoed += string(data)
	}
	if !strings.Contains(echoed, reference) {
		t.Errorf("%s (%s): the echo was dropped rather than written as its reference: %s", tool, call.scheme, echoed)
	}
}

// openCanaryShell starts an interactive shell for terminal_send.
func openCanaryShell(t *testing.T, executor *toolexecution.Executor, root string) string {
	t.Helper()
	out, err := executor.Invoke(t.Context(), "terminal_open", map[string]any{"command": "sh"}, sessionContext(root, "terminal-shell"))
	testutil.FailErr(t, "open canary shell", err)
	var opened struct {
		ID string `json:"id"`
	}
	testutil.FailErr(t, "decode canary shell", json.Unmarshal([]byte(out), &opened))
	t.Cleanup(func() {
		_, _ = executor.Invoke(context.Background(), "terminal_close", map[string]any{"id": opened.ID}, sessionContext(root, "terminal-close"))
	})
	return opened.ID
}

// waitReceived lets a pty-driven consumer finish writing what it saw.
func waitReceived(ctx context.Context, received func() string) string {
	var got string
	for ctx.Err() == nil {
		if got = received(); got == canaryValue {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	return got
}
