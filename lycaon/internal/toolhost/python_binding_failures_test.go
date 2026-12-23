package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type invocationLog struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (l *invocationLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data.Write(p)
}

type invocationHandler struct {
	slog.Handler
	scope *invocationLog
}

func (h invocationHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return ctx.Value(h.scope) != nil && h.Handler.Enabled(ctx, level)
}

func (h invocationHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h invocationHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

// The default logger is process-wide, so capture only the invocation and its children.
func invocationDiagnostics(ctx context.Context, invoke func(context.Context)) []byte {
	previous := slog.Default()
	writer, flags := log.Writer(), log.Flags()
	defer func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}()
	var logs invocationLog
	slog.SetDefault(slog.New(invocationHandler{Handler: slog.NewJSONHandler(&logs, nil), scope: &logs}))
	invoke(context.WithValue(ctx, &logs, true))
	logs.mu.Lock()
	defer logs.mu.Unlock()
	return bytes.Clone(logs.data.Bytes())
}

func TestPythonBindingLoaderErrorsAtEntries(t *testing.T) {
	f := newComposedProgramFixture(t)
	// This service cannot execute a guest. Reaching it would return a runtime error.
	runner := &portablePythonRunner{service: &portablepython.Service{}, boundary: f.Boundary, secrets: f.Runtime.Executor.Secrets}
	f.Runtime.PortablePython = runner
	code := map[string]any{"code": "print('guest started')"}
	other := errors.New("unrelated loader failure")
	for _, row := range []struct {
		name  string
		cause error
	}{
		{"cancellation", context.Canceled},
		{"deadline", context.DeadlineExceeded},
		{"ordinary error", other},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			if errors.Is(row.cause, context.DeadlineExceeded) {
				cancel()
				ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			}
			defer cancel()
			reads := 0
			ctx = toolexecution.WithSecretBindingLoader(ctx, func() (map[string]string, error) {
				reads++
				if errors.Is(row.cause, context.Canceled) {
					cancel()
				}
				if err := ctx.Err(); err != nil {
					return nil, fmt.Errorf("loading bindings: %w", err)
				}
				return nil, other
			})
			raw, err := f.Invoke(t, ctx, "python", code, runner.Run)
			if raw != "" || !errors.Is(err, row.cause) || toolrejection.AsToolReject(err) != nil || reads != 1 {
				t.Fatalf("Python lookup lost its %s cause or reached the guest", row.name)
			}
		})
	}

	store := testdbfixture.Open(t, "bindings.db")
	runner.secrets.SetSecretResolver(secretcap.NewWithStore(store, nil, nil))
	for _, name := range []string{"cancelled store query", "expired store query"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if name == "expired store query" {
				ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer cancel()
			}
			raw, err := f.Invoke(t, ctx, "python", code, runner.Run)
			if raw != "" || !errors.Is(err, ctx.Err()) || toolrejection.AsToolReject(err) != nil {
				t.Fatalf("Python classified %s as a storage failure", name)
			}
		})
	}
	_, err := store.ExecContext(t.Context(), "ALTER TABLE managed_secrets RENAME TO fixture_unavailable")
	testutil.FailErr(t, "make the disposable binding table unavailable", err)
	var raw string
	logs := invocationDiagnostics(t.Context(), func(ctx context.Context) {
		raw, err = f.Invoke(t, ctx, "python", code, runner.Run)
	})
	reject := toolrejection.AsToolReject(err)
	const outage = "SECRET_STORE_UNAVAILABLE"
	if raw != "" || reject == nil || reject.Code.String() != outage || !reject.BeforeEffect || len(reject.Data) != 0 {
		t.Fatal("direct Python did not publish a before-effect store refusal")
	}
	if bytes.Contains(logs, []byte("fixture_unavailable")) || bytes.Contains(logs, []byte("guest started")) {
		t.Fatal("Python invocation diagnostics exposed database or guest details")
	}
	warnings := 0
	for line := range bytes.Lines(logs) {
		var entry struct {
			Message      string `json:"msg"`
			Level        string `json:"level"`
			CauseType    string `json:"cause_type"`
			DatabaseCode int    `json:"database_code"`
		}
		testutil.FailErr(t, "read operator diagnostic", json.Unmarshal(line, &entry))
		if entry.Message == "visible managed secret bindings query failed" {
			warnings++
			if entry.Level != "WARN" || entry.CauseType != "*sqlite.Error" || entry.DatabaseCode != 1 {
				t.Fatal("missing safe database failure diagnostics")
			}
		}
	}
	if warnings != 1 {
		t.Fatalf("binding failure diagnostics = %d, want 1", warnings)
	}

	raw, err = f.Call(t, t.Context(), "touch x; pytest -q")
	testutil.FailErr(t, "run command through binding failure", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode command outcome", json.Unmarshal([]byte(raw), &outcome))
	if outcome.Status != 2 || outcome.StopCode != outage || outcome.Refusal == nil || outcome.Refusal.Code != outage || outcome.CompletedEffects != 1 || outcome.UncertainEffects != 0 {
		t.Fatalf("command stop=%s status=%d completed=%d uncertain=%d", outcome.StopCode, outcome.Status, outcome.CompletedEffects, outcome.UncertainEffects)
	}
	_, err = os.Stat(filepath.Join(f.Dir, "x"))
	testutil.FailErr(t, "verify completed touch", err)
	for _, step := range []struct{ name, state, certainty, stop string }{
		{"touch", "completed", "completed", ""}, {"pytest", "refused", "none", outage},
	} {
		var state, certainty, stop string
		err = f.Database.QueryRowContext(t.Context(), "SELECT state,effect_certainty,stop_code FROM invocation_program_executions WHERE program_id=? AND native_command=?", outcome.ProgramID, step.name).Scan(&state, &certainty, &stop)
		testutil.FailErr(t, "read durable "+step.name+" child", err)
		if state != step.state || certainty != step.certainty || stop != step.stop {
			t.Fatalf("durable %s state=%s certainty=%s stop=%s", step.name, state, certainty, stop)
		}
	}
}

func TestPythonUnresolvedRequiredProfileStopsWorkspaceMetadata(t *testing.T) {
	ctx := t.Context()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "readonly_profile", Tools: map[string]bool{"python": true, "command": true}, CommandEffects: pyEffectReadOnly},
	})

	// Nil boundary must not mark an unresolved profile.
	nilEffects, nilUnresolved := resolvePythonAllowedEffects(ctx, nil, tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "nonexistent_profile_xyz"},
	})
	if nilUnresolved || !nilEffects.Allows(pyEffectMutation) {
		t.Fatalf("nil boundary = (%v, %v), want (mutation allowed, unresolved=false)", nilEffects, nilUnresolved)
	}

	// Valid restricted profile resolves cleanly without unresolvedProfile stop.
	roTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "readonly_profile", SessionID: "sess-ro"},
		Turn:     tools.InvocationTurn{TurnSurfaceID: "implement_investigate"},
	}
	roEffects, roUnresolved := resolvePythonAllowedEffects(ctx, boundary, roTC)
	if roUnresolved || roEffects.Allows(pyEffectMutation) {
		t.Fatalf("readonly_profile = (%v, %v), want (no mutation, unresolved=false)", roEffects, roUnresolved)
	}
	roPolicy := buildPythonSessionPolicy(roTC, "python", false, roUnresolved, nil, nil)
	if dec := roPolicy(ctx, pythonruntime.ReachedOperation{
		Family:    pythonruntime.EffectFilesystemMetadata,
		Operation: "stat",
		Target:    pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RelPath: ""},
	}); dec.Kind != pythonruntime.DecisionAllow {
		t.Fatalf("valid restricted profile root metadata = %+v, want DecisionAllow", dec)
	}

	// Unresolved required profile keeps read-only fallback and stops workspace metadata/read/write.
	unkTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "nonexistent_profile_xyz", SessionID: "sess-unk"},
		Turn:     tools.InvocationTurn{TurnSurfaceID: "implement_investigate"},
	}
	unkEffects, unkUnresolved := resolvePythonAllowedEffects(ctx, boundary, unkTC)
	if !unkUnresolved || unkEffects.Allows(pyEffectMutation) {
		t.Fatalf("unresolved profile = (%v, %v), want (no mutation, unresolved=true)", unkEffects, unkUnresolved)
	}
	unkPolicy := buildPythonSessionPolicy(unkTC, "python", false, unkUnresolved, nil, nil)
	for _, tcCase := range []struct {
		name   string
		family pythonruntime.EffectFamily
		rel    string
	}{
		{"root_metadata", pythonruntime.EffectFilesystemMetadata, ""},
		{"subdir_metadata", pythonruntime.EffectFilesystemMetadata, "sub"},
		{"workspace_read", pythonruntime.EffectFilesystemRead, "readable.txt"},
		{"workspace_write", pythonruntime.EffectFilesystemWrite, "unknown_profile.txt"},
	} {
		dec := unkPolicy(ctx, pythonruntime.ReachedOperation{
			Family:    tcCase.family,
			Operation: "stat",
			Target:    pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RelPath: tcCase.rel},
		})
		if dec.Kind != pythonruntime.DecisionStop || dec.Condition != pythonadmission.ConditionEffectDenied {
			t.Fatalf("unresolved profile %s = %+v, want DecisionStop(ConditionEffectDenied)", tcCase.name, dec)
		}
	}
	// Non-workspace namespace metadata (e.g. scratch) is not treated as a workspace profile stop.
	if dec := unkPolicy(ctx, pythonruntime.ReachedOperation{
		Family:    pythonruntime.EffectFilesystemMetadata,
		Operation: "stat",
		Target:    pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceScratch, RelPath: ""},
	}); dec.Kind != pythonruntime.DecisionAllow {
		t.Fatalf("unresolved profile scratch metadata = %+v, want DecisionAllow", dec)
	}
}

func TestPythonRootlessAndSoleRootRemovalAfterApproval(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	tcWithRoot := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r-sole",
			Roots: []projectroot.RootRef{{
				ID:        "r-sole",
				Label:     "sole",
				Variable:  "sole",
				Path:      rootDir,
				IsPrimary: true,
			}},
		},
	}
	layoutWithRoot := projectpaths.BuildPythonLayout(tcWithRoot, false)
	boundCWD, err := projectpaths.BindPythonCWD(ctx, tcWithRoot, layoutWithRoot, "")
	testutil.FailErr(t, "bind default cwd before approval", err)

	// 1. Sole root removed after default-cwd approval -> must fail closed before dispatch.
	runner := &portablePythonRunner{service: &portablepython.Service{}}
	var tcVanished tools.ToolContext
	tcVanished.Host.BoundPython = &projectpaths.PythonBoundInvocation{
		CWD:    boundCWD,
		HasCWD: true,
	}
	_, err = runner.Run(ctx, map[string]any{"code": "print(1)"}, tcVanished)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.CwdOutOfScope {
		t.Fatalf("sole root removed after approval: err=%v (reject=%+v), want CWD_OUT_OF_SCOPE", err, reject)
	}

	// 2. Detached-root context (no admitted folders) refuses ordinary code, explicit cwd,
	//    and script runs with CWD_OUT_OF_SCOPE.
	tcDetached := tools.ToolContext{}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"detached_code", map[string]any{"code": "print(1)"}},
		{"detached_explicit_cwd", map[string]any{"code": "print(1)", "cwd": "."}},
		{"detached_script", map[string]any{"script": "run.py"}},
	} {
		_, err = runner.Run(ctx, call.args, tcDetached)
		if r := toolrejection.AsToolReject(err); r == nil || r.Code != policycode.CwdOutOfScope {
			t.Fatalf("%s: err=%v (reject=%+v), want CWD_OUT_OF_SCOPE", call.name, err, r)
		}
	}
}

func TestPythonApprovalAndExecutionAgreeOnWorkingDirectory(t *testing.T) {
	ctx := toolexecution.WithSecretBindingLoader(t.Context(), func() (map[string]string, error) { return nil, nil })
	// This service cannot execute a guest; reaching it means execution needed no working directory.
	runner := &portablePythonRunner{service: &portablepython.Service{}}
	var detached tools.ToolContext
	type call struct {
		name string
		args map[string]any
	}
	var calls []call
	for _, module := range pythoncatalog.ManifestModules() {
		calls = append(calls,
			call{module, map[string]any{"module": module}},
			call{module + " with cwd", map[string]any{"module": module, "cwd": "."}},
		)
	}
	calls = append(calls,
		call{"project module", map[string]any{"module": "json.tool"}},
		call{"code", map[string]any{"code": "print(1)"}},
		call{"script", map[string]any{"script": "run.py"}},
	)
	needsCWD := func(err error) bool {
		r := toolrejection.AsToolReject(err)
		return r != nil && r.Code == policycode.CwdOutOfScope
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			validated, err := projectpaths.ValidatePythonToolArgs(c.args)
			testutil.FailErr(t, "validate python args", err)
			want := c.args["cwd"] != nil || !validated.RunsFromManifest()
			bound, approvalErr := projectpaths.BindPythonApproval(ctx, detached, validated)
			if needsCWD(approvalErr) != want {
				t.Fatalf("approval needed cwd = %t (err=%v), want %t", needsCWD(approvalErr), approvalErr, want)
			}
			_, execErr := runner.Run(ctx, c.args, detached)
			if needsCWD(execErr) != want {
				t.Fatalf("execution needed cwd = %t (err=%v), want %t", needsCWD(execErr), execErr, want)
			}
			if approvalErr == nil {
				approved := detached
				approved.Host.BoundPython = &bound
				if _, err := runner.Run(ctx, c.args, approved); needsCWD(err) || toolrejection.AsToolReject(err) != nil {
					t.Fatalf("execution refused the approved binding: %v", err)
				}
			}
		})
	}
}

// A completed command can wake the coordinator with its values still attached.
// Independently invoked Python must use current visibility on each new call.
func assertIndependentPythonBindings(t *testing.T, f *programtest.Fixture, runner *portablePythonRunner, counter *bindingReadCounter, values *bindingValueCounter, reference string) {
	t.Helper()
	testutil.FailErr(t, "register Python", f.Runtime.Registry.Register("python", runner.Run))
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"python": true}}}
	})
	old, cancel := context.WithCancel(sandbox.WithSessionID(t.Context(), f.Session))
	attempts := 0
	inherited := toolexecution.WithSecretBindingLoader(old, func() (map[string]string, error) {
		attempts++
		return nil, old.Err()
	})
	wake := context.WithoutCancel(inherited)
	cancel()
	empty := toolexecution.WithSecretBindings(wake, nil)
	// Inside an existing operation even a nil snapshot is authoritative.
	env, err := guestEnvironment(empty, f.Runtime.Executor.Secrets, tools.ToolContext{}, nil)
	if err != nil || len(env) != 0 || attempts != 0 {
		t.Fatal("loaded empty snapshot was ignored")
	}
	invoke := func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "python", args, tc)
	}
	code := map[string]any{"code": "import os; print(os.getenv('SERVICE_TOKEN') == " + strconv.Quote(reference) + ")"}
	for _, ctx := range []context.Context{wake, empty, toolexecution.WithSecretBindings(wake, map[string]string{"SERVICE_TOKEN": "old"})} {
		before, valueBefore := counter.reads.Load(), values.reads.Load()
		raw, err := f.Invoke(t, ctx, "python", code, invoke)
		testutil.FailErr(t, "run direct Python after wake", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode direct Python after wake", json.Unmarshal([]byte(raw), &out))
		if !out.CleanCompletion || out.Stdout != "True\n" || counter.reads.Load()-before != 1 || values.reads.Load() != valueBefore || attempts != 0 {
			t.Fatal("new invocation did not obtain exactly one fresh metadata snapshot")
		}
	}
	_, err = f.Database.ExecContext(t.Context(), "ALTER TABLE managed_secrets RENAME TO fixture_unavailable")
	testutil.FailErr(t, "simulate current binding outage", err)
	raw, err := f.Invoke(t, empty, "python", code, invoke)
	if reject := toolrejection.AsToolReject(err); raw != "" || reject == nil || reject.Code != policycode.SecretStoreUnavailable || !reject.BeforeEffect || attempts != 0 {
		t.Fatal("inherited state bypassed a current metadata failure")
	}
}
