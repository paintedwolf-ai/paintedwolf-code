package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestPythonBindingLoaderErrorsAtEntries(t *testing.T) {
	f := newComposedProgramFixture(t)
	// This service cannot execute a guest. Reaching it would return a runtime error.
	runner := &PortablePythonRunner{service: &portablepython.Service{}, boundary: f.Boundary, secrets: f.Runtime.Executor.Secrets}
	f.Runtime.PortablePython = runner
	probe := func(ctx context.Context) error {
		var tc tools.ToolContext
		tc.Identity.ProjectID, tc.Identity.SessionID = testdbseed.DefaultProjectID, f.Session
		_, err := runner.ExecuteCommand(ctx, command.PythonExecutionRequest{ToolCtx: tc, Mode: pythonruntime.ModeCode, Code: "print('guest started')"})
		return err
	}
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
			err := probe(ctx)
			if !errors.Is(err, row.cause) || toolrejection.AsToolReject(err) != nil || reads != 1 {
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
			err := probe(ctx)
			if !errors.Is(err, ctx.Err()) || toolrejection.AsToolReject(err) != nil {
				t.Fatalf("Python classified %s as a storage failure", name)
			}
		})
	}
	_, err := store.ExecContext(t.Context(), "ALTER TABLE managed_secrets RENAME TO fixture_unavailable")
	testutil.FailErr(t, "make the disposable binding table unavailable", err)
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	err = probe(t.Context())
	reject := toolrejection.AsToolReject(err)
	const outage = "SECRET_STORE_UNAVAILABLE"
	if reject == nil || reject.Code != outage || !reject.BeforeEffect || len(reject.Data) != 0 {
		t.Fatal("bundled Python did not publish a before-effect store refusal")
	}
	var entry struct {
		Message      string `json:"msg"`
		CauseType    string `json:"cause_type"`
		DatabaseCode int    `json:"database_code"`
	}
	testutil.FailErr(t, "read operator diagnostic", json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry))
	if entry.Message != "visible managed secret bindings query failed" || entry.CauseType != "*sqlite.Error" || entry.DatabaseCode != 1 || strings.Contains(logs.String(), "fixture_unavailable") || strings.Contains(logs.String(), "guest started") {
		t.Fatal("missing safe database failure diagnostics")
	}

	raw, err := f.Call(t, t.Context(), "touch x; pytest -q")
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
