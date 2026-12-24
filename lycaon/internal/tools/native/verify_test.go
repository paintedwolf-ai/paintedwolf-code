package native_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerifyRunsSelectedBashProgramWithOwnReceipt(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "value=$(printf checked); printf '%s' \"$value\"" }}
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{}, tool.Run)
	testutil.FailErr(t, "selected program", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode program", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.ResultVersion != 2 || result.Outcome != "passed" || result.Status != 0 || result.Stdout != "checked" || out.SourceRun == nil || !out.SourceRun.IsCheck || out.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("result=%s source=%+v", raw, out.SourceRun)
	}
	recovered, err := f.Runtime.ReceiptResult(t.Context(), f.Session, result.ProgramID)
	testutil.FailErr(t, "recover program result", err)
	var receipt command.ProgramOutcome
	testutil.FailErr(t, "decode recovery", json.NewDecoder(strings.NewReader(recovered)).Decode(&receipt))
	if receipt.ResultVersion != 2 || receipt.Outcome != "" {
		t.Fatalf("recovery version or invented verdict: %s", recovered)
	}
	var name string
	testutil.FailErr(t, "parent tool identity", f.Database.QueryRowContext(t.Context(), "SELECT tool_name FROM invocation_receipts WHERE id = (SELECT parent_receipt_id FROM invocation_programs LIMIT 1)").Scan(&name))
	if name != "verify" {
		t.Fatalf("initiating tool=%q", name)
	}
}

func TestVerifyRejectsSubstituteBeforeProgramStarts(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "true" }}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "false"}, tool.Run)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.VerifyDeclaredCommandOverride || len(f.Programs(t)) != 0 {
		t.Fatalf("programs=%v error=%v", f.Programs(t), err)
	}
}

func TestVerifyWithoutSelectedCheckNeedsSource(t *testing.T) {
	tool := &native.VerifyTool{}
	_, err := tool.Run(t.Context(), map[string]any{}, tools.ToolContext{})
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.VerifyCommandUndeclared {
		t.Fatalf("error=%v", err)
	}
}

func TestVerifyExplicitSelectedBashSource(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	source := "value=$(printf checked); printf '%s' \"$value\""
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return source }}
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": source}, tool.Run)
	testutil.FailErr(t, "selected Bash source", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.Outcome != "passed" || result.Stdout != "checked" {
		t.Fatalf("result=%s", raw)
	}
}

func TestVerifyFailedProgramProducesFailedCheck(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime}
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "false"}, tool.Run)
	testutil.FailErr(t, "failed check execution", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.Status != 1 || result.Outcome != "failed" || out.SourceRun == nil || out.SourceRun.Verdict != api.SourceVerdictFailed {
		t.Fatalf("result=%s source=%+v", raw, out.SourceRun)
	}
}

func TestVerifyRunningJobsHaveNoVerdict(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "sleep 5 &"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "start check job", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.Outcome != "" || out.SourceRun != nil {
		t.Fatalf("unsettled check acquired verdict: %s %+v", raw, out.SourceRun)
	}
}

func TestVerifyRefusedProgramIsUnverifiable(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	f.Runtime.ExternalHidden = true
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "external -- /bin/echo never"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "refused check", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.Outcome != "unverifiable" || out.SourceRun == nil || out.SourceRun.Verdict != api.SourceVerdictUnverifiable {
		t.Fatalf("refused check: %s %+v", raw, out.SourceRun)
	}
}

func TestVerifyBindsEvidenceToSourceBeforeExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.Observations = ledger.Inventory
		tc.Effects.Out = out
	}
	revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if revision == "" || root == "" {
		t.Fatal("fixture source identity unavailable")
	}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "true"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "source-bound check", err)
	if out.SourceRun == nil || out.SourceRun.SourceRevision != revision || out.SourceRun.SourceRootDigest != root {
		t.Fatalf("source identity=%+v want %s %s", out.SourceRun, revision, root)
	}
}

func TestVerifySchemaRefusesSeparatePipelineBeforeExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load tool schemas", err)
	f.Runtime.Executor.Metadata.SetToolSchemas(schemas)
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "true" }}
	testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", tool.Run))
	f.Runtime.Executor.SetProgramEntry("verify", nil)
	_, err = f.Invoke(t, t.Context(), "verify", map[string]any{"pipeline": []any{"true"}}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "verify", args, tc)
	})
	if rejection := toolrejection.AsToolReject(err); rejection == nil || rejection.Code != policycode.ToolArgsInvalid || len(f.Programs(t)) != 0 {
		t.Fatalf("schema bypassed: programs=%v error=%v", f.Programs(t), err)
	}
}

func TestVerifyWholeProgramVerdictPreservesEarlierNonzeroExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	source := "external -- /bin/sh -c 'printf diagnostic; exit 7'; printf reported"
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": source}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "run composed check", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode composed check", json.NewDecoder(strings.NewReader(raw)).Decode(&result))
	if result.Status != 0 || result.Outcome != "passed" || result.Verification == nil || result.Verification.Scope != "program" || result.Verification.ProgramID != result.ProgramID || result.Verification.Verdict != "passed" {
		t.Fatalf("whole-program verdict = %s", raw)
	}
	if out.SourceRun == nil || out.SourceRun.ProgramID != result.ProgramID || out.SourceRun.Command != source {
		t.Fatalf("verification lost submitted source: %+v", out.SourceRun)
	}
	if len(result.NonzeroExecutions) != 1 {
		t.Fatalf("nonzero executions = %+v", result.NonzeroExecutions)
	}
	child := result.NonzeroExecutions[0]
	if child.StatusCode == nil || *child.StatusCode != 7 || !child.OwnerInvoked || child.ExecutionID == "" || child.SourceUnitID != "submitted" || len(child.Outputs) == 0 {
		t.Fatalf("earlier execution evidence = %+v", child)
	}
}

func TestVerifyObjectiveCheckerWithRuntimeProgressStoreInlineAndFallback(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	store := progress.NewSQLStore(f.Database)
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })

	rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if rev == "" || rootDigest == "" {
		t.Fatal("fixture source identity unavailable")
	}

	rootFn := func(context.Context, string) string { return f.Session }
	f.Runtime.ProgressStore = store
	f.Runtime.RootSession = rootFn

	const turnID, asstID = "turn-verify", "asst-verify"
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := f.Database.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-verify', ?, 1, ?), ('entry-asst-verify', ?, 2, ?)`,
		f.Session, now, f.Session, now)
	testutil.FailErr(t, "seed turn entries", err)
	_, err = f.Database.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES (?, 'entry-turn-verify', ?, 'user', 'user', 'user', 'trusted', 'message', 'verify', 1, 1, ?),
		       (?, 'entry-asst-verify', ?, 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`,
		turnID, f.Session, now, asstID, f.Session, now)
	testutil.FailErr(t, "seed turn messages", err)

	f.Configure = func(tc *tools.ToolContext) {
		tc.Turn.UserIntentID = turnID
		tc.Source.Observations = ledger.Inventory
		tc.Effects.Out = &tools.ToolInvocationOut{}
	}

	// Declare objective p1 matching exact command "sleep 0".
	exactMut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Exact native check"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": rootDigest, "version": rev},
			"predicate": map[string]any{"kind": "exit_status", "checker": "sleep 0", "selector": "exact", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare exact objective", err)
	exactAdded, err := store.Apply(t.Context(), f.Session, exactMut, progress.ApplyOptions{TurnID: turnID})
	testutil.FailErr(t, "apply exact objective", err)
	exactObjID := exactAdded.AddedItemIDs[0]

	receipts := f.Recorder.VerificationReceipts()
	tool := &native.VerifyTool{
		Programs:      f.Runtime,
		Progress:      store,
		RootSession:   rootFn,
		ChildReceipt:  receipts.ReadChild,
		MatchingChild: receipts.MatchingChild,
	}
	invokeVerify := func(args map[string]any) (string, error) {
		return f.Invoke(t, t.Context(), "verify", args, func(ctx context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			_, updErr := f.Database.ExecContext(ctx, `UPDATE invocation_receipts SET assistant_message_id = ? WHERE id = ?`, asstID, tc.Invocation.ID)
			testutil.FailErr(t, "bind receipt assistant message", updErr)
			return tool.Run(ctx, a, tc)
		})
	}

	// 1. Exact check settles inline (single settlement) and returns VerificationRecord for this program's child.
	rawExact, err := invokeVerify(map[string]any{
		"objective_id": exactObjID,
		"command":      "sleep 0",
	})
	testutil.FailErr(t, "run exact verify objective", err)
	var rec progress.VerificationRecord
	testutil.FailErr(t, "decode verification record", json.NewDecoder(strings.NewReader(rawExact)).Decode(&rec))
	if rec.Decision.Status != "verified" || len(rec.History) != 1 || rec.Decision.ReceiptID == "" {
		t.Fatalf("expected inline-settled verified record with 1 history attempt, got %s", rawExact)
	}
	exactChildID := rec.Decision.ReceiptID

	// 2. Later variant on the SAME objective (with earlier history already present) must NOT return stale
	// VerificationRecord and must preserve the raw scoped ProgramOutcome without adding a second observation.
	rawVariant, err := invokeVerify(map[string]any{
		"objective_id": exactObjID,
		"command":      "sleep 0.01",
	})
	testutil.FailErr(t, "run later variant on same objective", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode raw program outcome", json.NewDecoder(strings.NewReader(rawVariant)).Decode(&outcome))
	if outcome.ResultVersion != 2 || outcome.Status != 0 || outcome.Outcome != "passed" || outcome.ProgramID == "" {
		t.Fatalf("expected raw ProgramOutcome fallback for variant, got %s", rawVariant)
	}
	snap, err := store.Snapshot(t.Context(), f.Session)
	testutil.FailErr(t, "snapshot after variant run", err)
	var foundExact *progress.VerificationRecord
	for _, row := range snap.Rows {
		if row.ID == exactObjID {
			foundExact = row.Verification
			break
		}
	}
	if foundExact == nil || len(foundExact.History) != 1 || foundExact.Decision.ReceiptID != exactChildID {
		t.Fatalf("variant mutated earlier exact verification history (rows=%d): %+v", len(snap.Rows), foundExact)
	}
}
