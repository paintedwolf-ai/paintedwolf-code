package command_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestProgramPublicationRecoversRetainedOutputWithoutReexecution(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	testutil.FailErr(t, "create captured source", os.WriteFile(filepath.Join(f.Dir, "source.txt"), []byte("captured bytes\n"), 0o600))
	_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_program_publication BEFORE UPDATE ON invocation_program_publications
		WHEN NEW.state = 'committed'
		BEGIN SELECT RAISE(ABORT, 'provenance write failed'); END`)
	testutil.FailErr(t, "install publication failure", err)

	result, err := f.Call(t, ctx, "cat source.txt")
	if err == nil || result != "" {
		t.Fatalf("failed publication returned result %q, error %v", result, err)
	}
	var programID string
	err = f.Database.QueryRowContext(ctx, `SELECT id FROM invocation_programs`).Scan(&programID)
	testutil.FailErr(t, "read program identity", err)
	physical := filepath.Join(f.OutputDir, programID+".stdout")
	if _, err := os.Stat(physical); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsettled stream has a public file: %v", err)
	}
	before, err := f.Recorder.ProjectProgram(ctx, f.Session, programID, 1)
	testutil.FailErr(t, "read pending receipt", err)
	if len(before.Program.Outputs) != 0 || len(f.Delivered()) != 0 {
		t.Fatal("unsettled program reports delivery")
	}
	if recovered, err := f.Runtime.ReceiptResult(ctx, f.Session, programID); err == nil || recovered != "" {
		t.Fatalf("unsettled program reports a completed result: %q, %v", recovered, err)
	}

	_, err = f.Database.ExecContext(ctx, `DROP TRIGGER reject_program_publication`)
	testutil.FailErr(t, "remove publication failure", err)
	testutil.FailErr(t, "change source after execution", os.WriteFile(filepath.Join(f.Dir, "source.txt"), []byte("replacement bytes\n"), 0o600))
	resolver := func(_ context.Context, sessionID string) (string, error) {
		if sessionID != f.Session {
			t.Fatalf("publication resolved unexpected session %q", sessionID)
		}
		return f.OutputDir, nil
	}
	restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
	testutil.FailErr(t, "resume output publication", restarted.RecoverProgramPublications(ctx, resolver))
	testutil.FailErr(t, "repeat output reconciliation", restarted.RecoverProgramPublications(ctx, resolver))

	body, err := os.ReadFile(physical)
	testutil.FailErr(t, "read recovered program output", err)
	if string(body) != "captured bytes\n" {
		t.Fatalf("recovered output = %q", body)
	}
	var programs int
	err = f.Database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_programs`).Scan(&programs)
	testutil.FailErr(t, "count program executions", err)
	if programs != 1 {
		t.Fatalf("recovery replayed execution: %d program receipts", programs)
	}
	after, err := f.Recorder.ProjectProgram(ctx, f.Session, programID, 1)
	testutil.FailErr(t, "read recovered receipt", err)
	if len(after.Program.Outputs) != 1 || len(f.Delivered()) != 0 {
		t.Fatal("recovery missed the window or claimed inline delivery")
	}
}

func newBudgetOverflowPublicationFixture(
	t *testing.T,
	smallCtxTokens int,
	escapedPayload string,
	mutatedNames []string,
) *programtest.Fixture {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	var touchSpec toolcontract.CommandSpecification
	for _, spec := range catalog.Commands {
		if spec.Name == "touch" {
			touchSpec = spec
			break
		}
	}
	if touchSpec.Name == "" {
		t.Fatal("touch command missing from catalog")
	}

	f := programtest.New(t, programtest.Options{
		Natives: func(dir string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"touch": {
					Tool: "write",
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
						bound, err := commandprogram.CatalogBinder{}.Bind(touchSpec, req.Argv)
						if err != nil {
							return command.NativePrepared{}, err
						}
						return command.NativePrepared{
							Review: bound.Review("write"),
							Invoke: func(ctx context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
								for _, name := range mutatedNames {
									abs := filepath.Join(dir, name)
									if err := os.WriteFile(abs, []byte("ok\n"), 0o600); err != nil {
										return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectAttempted}, err
									}
									if tc.Effects.Out != nil {
										tc.Effects.Out.RecordChangedFile(ctx, abs)
									}
								}
								return toolcontract.ProducerResult{
									Terminal:            toolcontract.ProducerCompleted,
									Complete:            true,
									PublicationEligible: true,
									EffectCertainty:     toolcontract.EffectCompleted,
								}, nil
							},
						}, nil
					},
				},
			}
		},
	})
	prevConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		if prevConfigure != nil {
			prevConfigure(tc)
		}
		tc.Host.ModelContextWindow = smallCtxTokens
	}
	testutil.FailErr(t, "write escaped fixture", os.WriteFile(filepath.Join(f.Dir, "escaped.txt"), []byte(escapedPayload), 0o600))
	return f
}

func TestProgramPublicationBudgetFitsNonzeroChildAndEscapedStream(t *testing.T) {
	ctx := t.Context()
	const smallCtxTokens = 32768
	budget := command.CommandOutputBudget(smallCtxTokens)

	// Build a real program combining:
	// 1. An earlier nonzero child with captured output (~1.1 KiB preview).
	// 2. Completed file mutations with long names so changed-files overflow triggers.
	// 3. A large escaping-heavy visible stdout near/above the 12 KiB ceiling.
	diag := strings.Repeat("nonzero-diagnostic-payload-", 40)
	escapedPayload := strings.Repeat("\"\\\\\n", 2600)
	var mutatedNames []string
	for i := range 24 {
		mutatedNames = append(mutatedNames, fmt.Sprintf("mutated_%02d_%s.txt", i, strings.Repeat("segment_", 12)))
	}
	source := fmt.Sprintf("external -- /bin/sh -c 'printf %q; exit 7'; touch trigger.txt; cat escaped.txt", diag)

	t.Run("committed_receipt_respects_budget_and_window_parity", func(t *testing.T) {
		f := newBudgetOverflowPublicationFixture(t, smallCtxTokens, escapedPayload, mutatedNames)

		raw, err := f.Call(t, ctx, source)
		testutil.FailErr(t, "run combined program", err)
		if len(raw) > budget {
			t.Fatalf("marshaled receipt = %d bytes, exceeds 12 KiB CommandOutputBudget %d", len(raw), budget)
		}

		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode ProgramOutcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.State != "completed" {
			t.Fatalf("outcome.State = %q, want completed (raw=%s)", outcome.State, raw)
		}
		execs := f.Executions(t)
		if execs["command"] != "completed;completed;" || execs["touch"] != "completed;" || outcome.ExecutedChildren != 3 {
			t.Fatalf("executions = %v, ExecutedChildren = %d; want command=completed;completed; touch=completed; ExecutedChildren=3", execs, outcome.ExecutedChildren)
		}
		for _, name := range mutatedNames {
			gotBytes, readErr := os.ReadFile(filepath.Join(f.Dir, name))
			testutil.FailErr(t, "read mutated file "+name, readErr)
			if string(gotBytes) != "ok\n" {
				t.Fatalf("mutated file %s = %q, want %q", name, string(gotBytes), "ok\n")
			}
		}
		if len(outcome.NonzeroExecutions) != 1 || len(outcome.NonzeroExecutions[0].Outputs) == 0 {
			t.Fatalf("expected earlier nonzero child with captured output, got %+v", outcome.NonzeroExecutions)
		}
		if gotTotal := len(outcome.ChangedFiles) + outcome.OmittedChangedFiles; gotTotal != len(mutatedNames) {
			t.Fatalf("changed files accounting = %d + %d, want %d", len(outcome.ChangedFiles), outcome.OmittedChangedFiles, len(mutatedNames))
		}
		if !outcome.ChangedFilesTruncated {
			t.Fatalf("expected changed files overflow with 12 KiB budget and 24 long names; got %d inline", len(outcome.ChangedFiles))
		}
		wantPath := "$output/" + outcome.ProgramID + ".effects"
		if outcome.ChangedFilesPath != wantPath {
			t.Fatalf("ChangedFilesPath = %q, want %q", outcome.ChangedFilesPath, wantPath)
		}
		effectsFile := filepath.Join(f.OutputDir, outcome.ProgramID+".effects")
		file, err := os.Open(effectsFile)
		testutil.FailErr(t, "open overflow effects file", err)
		defer func() { _ = file.Close() }()
		var paged []string
		sc := bufio.NewScanner(file)
		for sc.Scan() {
			var p string
			testutil.FailErr(t, "decode effects line", json.Unmarshal(sc.Bytes(), &p))
			paged = append(paged, p)
		}
		testutil.FailErr(t, "scan effects file", sc.Err())
		if !slices.Equal(paged, mutatedNames) {
			t.Fatalf("overflow effects file = %v, want %v", paged, mutatedNames)
		}

		proj, err := f.Recorder.ProjectProgram(ctx, f.Session, outcome.ProgramID, 4)
		testutil.FailErr(t, "project committed program", err)
		if !reflect.DeepEqual(proj.Program.Outputs, outcome.Outputs) {
			t.Fatalf("persisted delivery window %+v != delivered inline window %+v", proj.Program.Outputs, outcome.Outputs)
		}
		if len(proj.Program.Outputs) != 1 {
			t.Fatalf("expected single persisted stdout delivery window, got %d", len(proj.Program.Outputs))
		}
	})

	t.Run("pending_outputs_stay_invisible_before_commit_and_recover", func(t *testing.T) {
		f := newBudgetOverflowPublicationFixture(t, smallCtxTokens, escapedPayload, mutatedNames)
		_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_program_publication BEFORE UPDATE ON invocation_program_publications
			WHEN NEW.state = 'committed'
			BEGIN SELECT RAISE(ABORT, 'provenance write failed'); END`)
		testutil.FailErr(t, "install publication failure", err)

		raw, err := f.Call(t, ctx, source)
		if err == nil || raw != "" {
			t.Fatalf("failed publication returned result %q, err %v", raw, err)
		}
		if !strings.Contains(err.Error(), "provenance write failed") {
			t.Fatalf("failed publication error = %v, want trigger cause 'provenance write failed'", err)
		}
		execs := f.Executions(t)
		if execs["command"] != "completed;completed;" || execs["touch"] != "completed;" {
			t.Fatalf("executions = %v before publication abort; want command=completed;completed; touch=completed;", execs)
		}
		var programID string
		testutil.FailErr(t, "read program id", f.Database.QueryRowContext(ctx, `SELECT id FROM invocation_programs`).Scan(&programID))

		effectsFile := filepath.Join(f.OutputDir, programID+".effects")
		if _, err := os.Stat(effectsFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("uncommitted changed files have a public list: %v", err)
		}
		before, err := f.Recorder.ProjectProgram(ctx, f.Session, programID, 4)
		testutil.FailErr(t, "project pending program", err)
		if len(before.Program.Outputs) != 0 {
			t.Fatalf("pending program exposed delivery windows before commit: %+v", before.Program.Outputs)
		}
		if len(before.Nonzero) != 1 || len(before.Nonzero[0].Receipt.Outputs) != 0 {
			t.Fatalf("pending program exposed child outputs before commit: %+v", before.Nonzero)
		}

		forPub, err := invocation.ProjectProgramForPublication(ctx, f.Recorder, f.Session, programID, 4)
		testutil.FailErr(t, "project for publication", err)
		if len(forPub.Nonzero) != 1 || len(forPub.Nonzero[0].Receipt.Outputs) == 0 {
			t.Fatalf("ProjectProgramForPublication missed pending child outputs: %+v", forPub.Nonzero)
		}

		_, err = f.Database.ExecContext(ctx, `DROP TRIGGER reject_program_publication`)
		testutil.FailErr(t, "drop trigger", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "recover publication", restarted.RecoverProgramPublications(ctx, func(_ context.Context, _ string) (string, error) {
			return f.OutputDir, nil
		}))

		after, err := f.Recorder.ProjectProgram(ctx, f.Session, programID, 4)
		testutil.FailErr(t, "project recovered program", err)
		if len(after.Program.Outputs) != 1 || len(after.Nonzero) != 1 || len(after.Nonzero[0].Receipt.Outputs) == 0 {
			t.Fatalf("recovered program missing fitted window or child output: outputs=%+v nonzero=%+v", after.Program.Outputs, after.Nonzero)
		}
		list, err := os.Open(effectsFile)
		testutil.FailErr(t, "open recovered changed files list", err)
		defer func() { _ = list.Close() }()
		var recovered []string
		sc := bufio.NewScanner(list)
		for sc.Scan() {
			var p string
			testutil.FailErr(t, "decode recovered list line", json.Unmarshal(sc.Bytes(), &p))
			recovered = append(recovered, p)
		}
		testutil.FailErr(t, "scan recovered list", sc.Err())
		if !slices.Equal(recovered, mutatedNames) {
			t.Fatalf("recovered changed files list = %v, want %v", recovered, mutatedNames)
		}
	})
}

func TestAbandonedPreparingPublicationAgesOut(t *testing.T) {
	ctx := t.Context()

	t.Run("delivery_failure_without_stop", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.Dir, "source.txt"), []byte(strings.Repeat("x", 4096)+"\n"), 0o600))
		_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_stage BEFORE UPDATE ON invocation_program_publications
			WHEN NEW.state = 'staged'
			BEGIN SELECT RAISE(ABORT, 'stage failed'); END`)
		testutil.FailErr(t, "install stage failure trigger", err)

		if res, err := f.Call(t, ctx, "cat source.txt"); err == nil || res != "" {
			t.Fatalf("expected stage failure, got res=%q err=%v", res, err)
		}
		var programID, pubState string
		testutil.FailErr(t, "read publication state", f.Database.QueryRowContext(ctx, `SELECT program_id, state FROM invocation_program_publications`).Scan(&programID, &pubState))
		if pubState != "abandoned" {
			t.Fatalf("publication state after delivery failure = %q; want abandoned", pubState)
		}
		pending, err := f.Recorder.ProgramPublicationPending(ctx, f.Session, programID)
		testutil.FailErr(t, "check pending", err)
		if pending {
			t.Fatal("abandoned publication still reported as pending")
		}
		// Advance two assistant tool-call steps so the abandoned program's output is eligible to age out.
		for i := 1; i <= 2; i++ {
			stepID := fmt.Sprintf("m-%d", i)
			ts := fmt.Sprintf("2099-01-01T00:00:0%dZ", i)
			_, err = f.Database.ExecContext(ctx, `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, stepID, f.Session, 100+i, ts)
			testutil.FailErr(t, "seed session entry", err)
			_, err = f.Database.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
				VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`,
				stepID, stepID, f.Session, 100+i, 100+i, ts)
			testutil.FailErr(t, "seed assistant step", err)
		}
		var retained int64
		testutil.FailErr(t, "sum retained", f.Database.QueryRowContext(ctx, `SELECT COALESCE(SUM(retained_bytes), 0) FROM invocation_program_outputs WHERE program_id=? AND state='present'`, programID).Scan(&retained))
		if retained <= 0 {
			t.Fatalf("expected retained bytes > 0 before aging, got %d", retained)
		}
		space := f.Recorder.OutputSpace(f.Session, outputspace.Limits{Total: retained + 100, Result: 0, Start: 0})
		testutil.FailErr(t, "connect space", space.Connect(ctx, func(context.Context, string) error { return nil }))
		rel, err := space.ReserveText(ctx, 200)
		testutil.FailErr(t, "abandoned publication output should age out for new reservation", err)
		rel()
	})

	t.Run("restart_between_attach_and_stage", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		// Simulate a crash between attaching output and StageProgramPublication:
		// program is settled (or running), output is present, publication is still preparing.
		_, err := f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
			VALUES ('rec-crash', (SELECT project_id FROM sessions WHERE id=?), ?, 'call-crash', 'command', 'c', 'a', 'o', 'read_only', 'reversible', 'result', 'none', 'running', '2026-01-01T00:00:00Z')`, f.Session, f.Session)
		testutil.FailErr(t, "seed crashed receipt", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at, settled_at)
			VALUES ('prog-crash', 'rec-crash', 'exec-crash', 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z')`)
		testutil.FailErr(t, "seed crashed program", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_program_outputs (id, program_id, stream, reference, retention_claim_id, initiating_claim_id, blob_json, complete, redacted, mappings_json, created_at, state, retained_bytes)
			VALUES ('out-crash', 'prog-crash', 'stdout', 'ref-crash', 'claim-crash', 'claim-crash', '{}', 1, 0, '[]', '2026-01-01T00:00:01Z', 'present', 500)`)
		testutil.FailErr(t, "seed crashed output", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_program_publications (program_id, session_id, state) VALUES ('prog-crash', ?, 'preparing')`, f.Session)
		testutil.FailErr(t, "seed preparing publication", err)

		// Startup recovery interrupts running work, then RecoverProgramPublications
		// resolves orphaned preparing publications (abandoning those with no fallback).
		_, err = f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "startup InterruptRunning", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "startup RecoverProgramPublications", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))

		var pubState string
		testutil.FailErr(t, "read crashed publication state", f.Database.QueryRowContext(ctx, `SELECT state FROM invocation_program_publications WHERE program_id='prog-crash'`).Scan(&pubState))
		if pubState != "abandoned" {
			t.Fatalf("crashed preparing publication state = %q after restart; want abandoned", pubState)
		}
		for i := 1; i <= 2; i++ {
			stepID := fmt.Sprintf("mr-%d", i)
			ts := fmt.Sprintf("2099-01-01T00:00:0%dZ", i)
			_, err = f.Database.ExecContext(ctx, `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, stepID, f.Session, 200+i, ts)
			testutil.FailErr(t, "seed session entry", err)
			_, err = f.Database.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
				VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`,
				stepID, stepID, f.Session, 200+i, 200+i, ts)
			testutil.FailErr(t, "seed assistant step", err)
		}
		space := f.Recorder.OutputSpace(f.Session, outputspace.Limits{Total: 600, Result: 0, Start: 0})
		testutil.FailErr(t, "connect space", space.Connect(ctx, func(context.Context, string) error { return nil }))
		rel, err := space.ReserveText(ctx, 200)
		testutil.FailErr(t, "restarted abandoned output should age out", err)
		rel()
		var outState string
		testutil.FailErr(t, "read output state", f.Database.QueryRowContext(ctx, `SELECT state FROM invocation_program_outputs WHERE id='out-crash'`).Scan(&outState))
		if outState != "released" {
			t.Fatalf("out-crash state = %q; want released", outState)
		}
	})
}

func TestRecoverProgramPublicationsFinishesReleasingOutputsWithoutPublication(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})

	// Run a real command so it produces retained output and published files, then
	// delete its publication row and mark the output 'releasing' to simulate an
	// interrupted deletion in a chat with no unfinished publication.
	out, err := f.Call(t, ctx, "echo interrupted-release-body")
	testutil.FailErr(t, "run initial command", err)
	if !strings.Contains(out, "interrupted-release-body") {
		t.Fatalf("unexpected command output: %s", out)
	}

	var outputID, programID, executionID, stream, blobJSON string
	testutil.FailErr(t, "read retained output row", f.Database.QueryRowContext(ctx,
		`SELECT id, program_id, COALESCE(execution_id, ''), stream, blob_json FROM invocation_program_outputs WHERE stream = 'stdout' LIMIT 1`).
		Scan(&outputID, &programID, &executionID, &stream, &blobJSON))
	var ref tooloutput.RetainedStreamReference
	testutil.FailErr(t, "decode blob json", json.Unmarshal([]byte(blobJSON), &ref.Blob))
	blobPath := filepath.Join(f.Runtime.Blobs.Root, filepath.FromSlash(ref.Blob.Rel))
	if _, err := os.Lstat(blobPath); err != nil {
		t.Fatalf("expected stored blob before restart at %s: %v", blobPath, err)
	}
	pub := scratch.CommandOutput{ProgramID: programID, ExecutionID: executionID, Stream: stream}
	relPub, err := pub.Path()
	testutil.FailErr(t, "published output path", err)
	pubPath := filepath.Join(f.OutputDir, filepath.FromSlash(relPub))
	if _, err := os.Lstat(pubPath); err != nil {
		t.Fatalf("expected published copy before restart at %s: %v", pubPath, err)
	}

	_, err = f.Database.ExecContext(ctx, `DELETE FROM invocation_program_publications`)
	testutil.FailErr(t, "remove all publications", err)
	_, err = f.Database.ExecContext(ctx, `UPDATE invocation_program_outputs SET state = 'releasing' WHERE id = ?`, outputID)
	testutil.FailErr(t, "mark output releasing", err)

	// Restart without running any command: RecoverProgramPublications must clean
	// up the releasing output and its files on disk.
	restarted := &command.ProgramRuntime{
		Recorder:   f.Recorder,
		Provenance: f.Runtime.Provenance,
		Blobs:      f.Runtime.Blobs,
		Projector:  f.Runtime.Projector,
	}
	testutil.FailErr(t, "recover after restart", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
		return f.OutputDir, nil
	}))

	var state string
	var retained int64
	testutil.FailErr(t, "read output state after restart", f.Database.QueryRowContext(ctx,
		`SELECT state, retained_bytes FROM invocation_program_outputs WHERE id = ?`, outputID).Scan(&state, &retained))
	if state != "released" || retained != 0 {
		t.Fatalf("after restart: state=%q retained_bytes=%d; want released, 0", state, retained)
	}
	if _, err := os.Lstat(pubPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published file still on disk after restart recovery: %v", err)
	}
	if _, err := os.Lstat(blobPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stored blob still on disk after restart recovery: %v", err)
	}
}
