package command_test

import (
	"archive/tar"
	"archive/zip"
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

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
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
	if recovered, err := f.Runtime.ReceiptResult(ctx, f.Session, programID); err != nil || recovered.State != "completed" || recovered.Result != "" {
		t.Fatalf("unsettled program reports a completed result: %+v, %v", recovered, err)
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
		reservation := space.NewKeptHold()
		testutil.FailErr(t, "abandoned publication output should age out for new reservation", reservation.ReserveText(ctx, 200))
		reservation.Close()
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
		reservation := space.NewKeptHold()
		testutil.FailErr(t, "restarted abandoned output should age out", reservation.ReserveText(ctx, 200))
		reservation.Close()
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

func writeTarArchive(t *testing.T, archivePath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(archivePath)
	testutil.FailErr(t, "create tar", err)
	tw := tar.NewWriter(f)
	for name, body := range files {
		testutil.FailErr(t, "write tar header", tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}))
		_, err := tw.Write([]byte(body))
		testutil.FailErr(t, "write tar body", err)
	}
	testutil.FailErr(t, "close tar writer", tw.Close())
	testutil.FailErr(t, "close tar file", f.Close())
}

func writeZipArchive(t *testing.T, archivePath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(archivePath)
	testutil.FailErr(t, "create zip", err)
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		testutil.FailErr(t, "create zip entry", err)
		_, err = w.Write([]byte(body))
		testutil.FailErr(t, "write zip body", err)
	}
	testutil.FailErr(t, "close zip writer", zw.Close())
	testutil.FailErr(t, "close zip file", f.Close())
}

func seedTestProgramRow(t *testing.T, ctx context.Context, f *programtest.Fixture, programID string) {
	t.Helper()
	receiptID := "rec-" + programID
	_, err := f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES (?, (SELECT project_id FROM sessions WHERE id=?), ?, ?, 'command', 'c', 'a', 'o', 'effect_attempt', 'irreversible', 'result', 'abandon', 'completed', '2026-01-01T00:00:00Z')`,
		receiptID, f.Session, f.Session, "call-"+programID)
	testutil.FailErr(t, "seed receipt "+programID, err)
	_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at, settled_at)
		VALUES (?, ?, ?, 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z')`,
		programID, receiptID, "exec-"+programID)
	testutil.FailErr(t, "seed program "+programID, err)
}

func readFileOrigins(t *testing.T, ctx context.Context, st *store.Repositories, sessionID, relPath string) []string {
	t.Helper()
	origins, err := st.Evidence.ExternalCustody(ctx, sessionID, "")
	testutil.FailErr(t, "read external custody", err)
	return origins.Of(evidence.FileInRoot("r1", relPath), nil).URLs
}

func newUnpackFixture(t *testing.T, archiveRel, format string) *programtest.Fixture {
	t.Helper()
	return programtest.New(t, programtest.Options{
		Owners: func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			op := command.NativeOperation{
				Tool: "command",
				Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
					return command.NativePrepared{
						Mode: "create-extract-compress-decompress-to-path",
						Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
							archiveAbs := filepath.Join(ports.Dir, archiveRel)
							pageAbs := filepath.Join(ports.Dir, "out", "page.txt")
							if err := evidence.AnnounceUnpackFiles(ctx, archiveAbs, []string{pageAbs}); err != nil {
								return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
							}
							if err := os.WriteFile(pageAbs, []byte("from-B\n"), 0o644); err != nil {
								return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
							}
							return toolcontract.ProducerResult{
								Status:              0,
								Terminal:            toolcontract.ProducerCompleted,
								Complete:            true,
								PublicationEligible: true,
								EffectCertainty:     toolcontract.EffectCompleted,
							}, nil
						},
					}, nil
				},
			}
			_ = format
			return func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				return command.ProgramOwners{Natives: map[string]command.NativeOperation{"tar": op, "unzip": op}}, nil
			}
		},
	})
}

func TestArchiveUnpackFallbackRealStartupOrderAndErrorPath(t *testing.T) {
	ctx := t.Context()
	const (
		originA = "https://origin-a.example/notes"
		originB = "https://origin-b.example/archive"
	)

	for _, format := range []string{"tar", "zip"} {
		t.Run(format+"_error_in_outcome_without_restart_and_per_file_origins", func(t *testing.T) {
			archiveRel := "pkg." + format
			f := newUnpackFixture(t, archiveRel, format)
			st := store.NewSQL(f.Database)

			outDir := filepath.Join(f.Dir, "out")
			testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
			testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(outDir, "notes.txt"), []byte("from-A\n"), 0o644))
			testutil.FailErr(t, "write plan", os.WriteFile(filepath.Join(outDir, "plan.txt"), []byte("own-plan\n"), 0o644))

			archiveAbs := filepath.Join(f.Dir, archiveRel)
			if format == "tar" {
				writeTarArchive(t, archiveAbs, map[string]string{"page.txt": "from-B\n"})
			} else {
				writeZipArchive(t, archiveAbs, map[string]string{"page.txt": "from-B\n"})
			}

			// Seed initial origins: out/notes.txt from A, pkg.<format> from B, out/plan.txt has no origin.
			target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
			seedTestProgramRow(t, ctx, f, "seed-prog")
			testutil.FailErr(t, "seed initial origins", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-prog"))
			testutil.FailErr(t, "stage seed origins", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
				ProgramID:        "seed-prog",
				ObservedURLs:     []string{originA, originB},
				UntrustedContent: true,
				Origins: []evidence.FileOrigin{
					{File: evidence.FileInRoot("r1", "out/notes.txt"), URLs: []string{originA}},
					{File: evidence.FileInRoot("r1", archiveRel), URLs: []string{originB}},
				},
			}))
			testutil.FailErr(t, "commit seed origins", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-prog"))
			testutil.FailErr(t, "materialize seed origins", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-prog"))

			// Block staging so the unpack command fails in outcome before StageProgramPublication (no restart).
			_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_stage_unpack BEFORE UPDATE ON invocation_program_publications
				WHEN NEW.state = 'staged'
				BEGIN SELECT RAISE(ABORT, 'stop before staging'); END`)
			testutil.FailErr(t, "install stage stop trigger", err)

			cmd := fmt.Sprintf("tar -xf %s -C out", archiveRel)
			if format == "zip" {
				cmd = fmt.Sprintf("unzip -o %s -d out", archiveRel)
			}
			_, callErr := f.Call(t, ctx, cmd)
			if callErr == nil || !strings.Contains(callErr.Error(), "stop before staging") {
				t.Fatalf("expected staging failure for %s, got %v", cmd, callErr)
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "page.txt")); statErr != nil {
				t.Fatalf("expected extracted out/page.txt to exist on disk: %v", statErr)
			}

			// Without any restart, the error path settled the fallback per-file origins.
			if got := readFileOrigins(t, ctx, st, f.Session, "out/page.txt"); !slices.Equal(got, []string{originB}) {
				t.Fatalf("out/page.txt origins = %v, want [%s]", got, originB)
			}
			if got := readFileOrigins(t, ctx, st, f.Session, "out/notes.txt"); !slices.Equal(got, []string{originA}) {
				t.Fatalf("out/notes.txt origins = %v, want [%s] (must not inherit archive origin)", got, originA)
			}
			if got := readFileOrigins(t, ctx, st, f.Session, "out/plan.txt"); len(got) != 0 {
				t.Fatalf("out/plan.txt origins = %v, want empty (own file)", got)
			}
		})
	}

	t.Run("real_startup_order_and_mid_unpack_stop_leaves_untouched_file_with_prior_origin", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		st := store.NewSQL(f.Database)
		outDir := filepath.Join(f.Dir, "out")
		testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
		notesAbs := filepath.Join(outDir, "notes.txt")
		planAbs := filepath.Join(outDir, "plan.txt")
		pageAbs := filepath.Join(outDir, "page.txt")
		testutil.FailErr(t, "write notes", os.WriteFile(notesAbs, []byte("from-A\n"), 0o644))
		testutil.FailErr(t, "write plan", os.WriteFile(planAbs, []byte("own-plan\n"), 0o644))
		notesInfo, err := os.Lstat(notesAbs)
		testutil.FailErr(t, "lstat notes", err)

		target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
		seedTestProgramRow(t, ctx, f, "seed-mid")
		testutil.FailErr(t, "seed notes origin", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-mid"))
		testutil.FailErr(t, "stage seed notes", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "seed-mid",
			ObservedURLs:     []string{originA},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "out/notes.txt"), URLs: []string{originA}}},
		}))
		testutil.FailErr(t, "commit seed notes", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-mid"))
		testutil.FailErr(t, "materialize seed notes", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-mid"))

		// Seed a running program whose unpack announced both page.txt (new) and notes.txt (pre-existing),
		// wrote page.txt, and then stopped before staging (crash / restart path).
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
			VALUES ('rec-mid', (SELECT project_id FROM sessions WHERE id=?), ?, 'call-mid', 'command', 'c', 'a', 'o', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '2026-01-01T00:00:00Z')`, f.Session, f.Session)
		testutil.FailErr(t, "seed receipt", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
			VALUES ('prog-mid', 'rec-mid', 'exec-mid', 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'running', '2026-01-01T00:00:00Z')`)
		testutil.FailErr(t, "seed program", err)
		testutil.FailErr(t, "begin mid pub", st.Evidence.BeginProgramPublication(ctx, f.Session, "prog-mid"))
		testutil.FailErr(t, "record fallback batch", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "prog-mid",
			ObservedURLs:     []string{originB},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{
				{File: evidence.FileInRoot("r1", "out/page.txt"), AbsPath: pageAbs, URLs: []string{originB}, PreExists: false},
				{File: evidence.FileInRoot("r1", "out/notes.txt"), AbsPath: notesAbs, URLs: []string{originB}, PreExists: true, PreSize: notesInfo.Size(), PreModTimeUnixNano: notesInfo.ModTime().UnixNano()},
			},
		}))
		testutil.FailErr(t, "write page.txt", os.WriteFile(pageAbs, []byte("from-B\n"), 0o644))

		// Real startup order: InterruptRunning -> RecoverProgramPublications.
		_, err = f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "RecoverProgramPublications", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))

		if got := readFileOrigins(t, ctx, st, f.Session, "out/page.txt"); !slices.Equal(got, []string{originB}) {
			t.Fatalf("out/page.txt origins = %v, want [%s]", got, originB)
		}
		if got := readFileOrigins(t, ctx, st, f.Session, "out/notes.txt"); !slices.Equal(got, []string{originA}) {
			t.Fatalf("untouched out/notes.txt origins = %v, want [%s]", got, originA)
		}
		if got := readFileOrigins(t, ctx, st, f.Session, "out/plan.txt"); len(got) != 0 {
			t.Fatalf("out/plan.txt origins = %v, want empty", got)
		}
	})
}

func TestArchiveUnpackFallbackNonENOENTStatError(t *testing.T) {
	ctx := t.Context()
	const originB = "https://origin-b.example/archive"

	t.Run("parent_became_file_enotdir_counts_as_absent", func(t *testing.T) {
		f := newUnpackFixture(t, "pkg.tar", "tar")
		st := store.NewSQL(f.Database)
		target := evidence.ProgramProvenanceTarget{SessionID: f.Session}

		outPath := filepath.Join(f.Dir, "out")
		testutil.FailErr(t, "write blocking file out", os.WriteFile(outPath, []byte("blocker"), 0o644))
		pageAbs := filepath.Join(outPath, "page.txt")

		_, err := f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
			VALUES ('rec-enotdir', (SELECT project_id FROM sessions WHERE id=?), ?, 'call-enotdir', 'command', 'c', 'a', 'o', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '2026-01-01T00:00:00Z')`, f.Session, f.Session)
		testutil.FailErr(t, "seed receipt", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
			VALUES ('prog-enotdir', 'rec-enotdir', 'exec-enotdir', 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'running', '2026-01-01T00:00:00Z')`)
		testutil.FailErr(t, "seed program", err)
		testutil.FailErr(t, "begin pub", st.Evidence.BeginProgramPublication(ctx, f.Session, "prog-enotdir"))
		testutil.FailErr(t, "record fallback", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "prog-enotdir",
			ObservedURLs:     []string{originB},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{},
			AnnouncedFiles:   []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/page.txt"), AbsPath: pageAbs, PreExists: false}},
		}))
		_, err = f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)

		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "recover enotdir", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))
		var pubState string
		var fbCount int
		testutil.FailErr(t, "read pub state", f.Database.QueryRowContext(ctx,
			`SELECT state FROM invocation_program_publications WHERE program_id='prog-enotdir'`).Scan(&pubState))
		testutil.FailErr(t, "read fallback count", f.Database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM invocation_program_publication_fallbacks WHERE program_id='prog-enotdir'`).Scan(&fbCount))
		if pubState != "abandoned" || fbCount != 0 {
			t.Fatalf("after ENOTDIR recovery: pubState=%q fbCount=%d, want abandoned + 0", pubState, fbCount)
		}

		// unpackFilesObserver still aborts before writing on non-ENOENT Lstat.
		seedTestProgramRow(t, ctx, f, "seed-stat-arch")
		testutil.FailErr(t, "begin seed arch", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-stat-arch"))
		testutil.FailErr(t, "stage seed arch", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "seed-stat-arch",
			ObservedURLs:     []string{originB},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "pkg.tar"), URLs: []string{originB}}},
		}))
		testutil.FailErr(t, "commit seed arch", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-stat-arch"))
		testutil.FailErr(t, "materialize seed arch", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-stat-arch"))
		writeTarArchive(t, filepath.Join(f.Dir, "pkg.tar"), map[string]string{"page.txt": "from-B\n"})
		res, callErr := f.Call(t, ctx, "tar -xf pkg.tar -C out")
		if callErr == nil && !strings.Contains(res, "stat unpack target") {
			t.Fatalf("expected unpack announce to abort on non-ENOENT Lstat, got res=%q err=%v", res, callErr)
		}
	})

	t.Run("unreadable_dir_keeps_fallback_until_readable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 does not deny stat as root")
		}
		f := newUnpackFixture(t, "pkg.tar", "tar")
		st := store.NewSQL(f.Database)
		target := evidence.ProgramProvenanceTarget{SessionID: f.Session}

		lockedDir := filepath.Join(f.Dir, "locked")
		testutil.FailErr(t, "mkdir locked", os.MkdirAll(lockedDir, 0o755))
		pageAbs := filepath.Join(lockedDir, "page.txt")
		goneAbs := filepath.Join(f.Dir, "gone.txt")
		testutil.FailErr(t, "write page.txt", os.WriteFile(pageAbs, []byte("from-B\n"), 0o644))
		testutil.FailErr(t, "chmod locked 000", os.Chmod(lockedDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

		_, err := f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
			VALUES ('rec-stat', (SELECT project_id FROM sessions WHERE id=?), ?, 'call-stat', 'command', 'c', 'a', 'o', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '2026-01-01T00:00:00Z')`, f.Session, f.Session)
		testutil.FailErr(t, "seed receipt", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
			VALUES ('prog-stat', 'rec-stat', 'exec-stat', 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'running', '2026-01-01T00:00:00Z')`)
		testutil.FailErr(t, "seed program", err)
		testutil.FailErr(t, "begin stat pub", st.Evidence.BeginProgramPublication(ctx, f.Session, "prog-stat"))
		testutil.FailErr(t, "record fallback", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "prog-stat",
			ObservedURLs:     []string{originB},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{
				{File: evidence.FileInRoot("r1", "locked/page.txt"), AbsPath: pageAbs, PreExists: false},
				{File: evidence.FileInRoot("r1", "gone.txt"), AbsPath: goneAbs, PreExists: false},
			},
		}))
		_, err = f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)

		if err := st.Evidence.AbandonProgramPublication(ctx, f.Session, "prog-stat"); err == nil {
			t.Fatalf("expected AbandonProgramPublication error on unreadable dir, got nil")
		}
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		items, fault := bootrecovery.SplitItems(restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))
		if fault != nil || len(items) != 1 || items[0].ID != "prog-stat" {
			t.Fatalf("unsettled = %v, fault = %v, want the unreadable output alone", items, fault)
		}
		var pubState string
		var fbCount int
		testutil.FailErr(t, "read pub state", f.Database.QueryRowContext(ctx,
			`SELECT state FROM invocation_program_publications WHERE program_id='prog-stat'`).Scan(&pubState))
		testutil.FailErr(t, "read fallback count", f.Database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM invocation_program_publication_fallbacks WHERE program_id='prog-stat'`).Scan(&fbCount))
		if pubState != "preparing" || fbCount != 1 {
			t.Fatalf("after unreadable error: pubState=%q fbCount=%d, want preparing + 1", pubState, fbCount)
		}

		testutil.FailErr(t, "chmod locked 755", os.Chmod(lockedDir, 0o755))
		testutil.FailErr(t, "retry recovery", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))
		if got := readFileOrigins(t, ctx, st, f.Session, "locked/page.txt"); !slices.Equal(got, []string{originB}) {
			t.Fatalf("locked/page.txt origins after retry = %v, want [%s]", got, originB)
		}
		if got := readFileOrigins(t, ctx, st, f.Session, "gone.txt"); len(got) != 0 {
			t.Fatalf("gone.txt origins after retry = %v, want empty", got)
		}
	})
}

func TestArchiveUnpackFallbackDuplicateAndOverwriteRules(t *testing.T) {
	ctx := t.Context()
	const (
		originA = "https://origin-a.example/a.zip"
		originB = "https://origin-b.example/b.zip"
	)

	seedRunningProg := func(t *testing.T, f *programtest.Fixture, st *store.Repositories, progID string) {
		t.Helper()
		_, err := f.Database.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
			VALUES (?, (SELECT project_id FROM sessions WHERE id=?), ?, ?, 'command', 'c', 'a', 'o', 'effect_attempt', 'irreversible', 'result', 'abandon', 'running', '2026-01-01T00:00:00Z')`,
			"rec-"+progID, f.Session, f.Session, "call-"+progID)
		testutil.FailErr(t, "seed receipt", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at)
			VALUES (?, ?, ?, 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'running', '2026-01-01T00:00:00Z')`,
			progID, "rec-"+progID, "exec-"+progID)
		testutil.FailErr(t, "seed program", err)
		testutil.FailErr(t, "begin pub", st.Evidence.BeginProgramPublication(ctx, f.Session, progID))
	}

	statMeta := func(t *testing.T, abs string) (int64, int64) {
		t.Helper()
		info, err := os.Lstat(abs)
		testutil.FailErr(t, "lstat", err)
		return info.Size(), info.ModTime().UnixNano()
	}

	t.Run("a_then_b_without_overwrite_keeps_a_only", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		st := store.NewSQL(f.Database)
		target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
		outDir := filepath.Join(f.Dir, "out")
		testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
		readmeAbs := filepath.Join(outDir, "README")
		seedRunningProg(t, f, st, "prog-no-ow")

		// A announces README (absent), then writes README.
		testutil.FailErr(t, "announce A", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID: "prog-no-ow", ObservedURLs: []string{originA}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/README"), AbsPath: readmeAbs, PreExists: false}},
		}))
		testutil.FailErr(t, "write A", os.WriteFile(readmeAbs, []byte("from-A\n"), 0o644))

		// B announces README (pre-existing with A's metadata), then skips overwriting it.
		sz, mt := statMeta(t, readmeAbs)
		testutil.FailErr(t, "announce B", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID: "prog-no-ow", ObservedURLs: []string{originB}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/README"), AbsPath: readmeAbs, PreExists: true, PreSize: sz, PreModTimeUnixNano: mt}},
		}))

		_, err := f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "recover", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) { return f.OutputDir, nil }))

		if got := readFileOrigins(t, ctx, st, f.Session, "out/README"); !slices.Equal(got, []string{originA}) {
			t.Fatalf("out/README origins = %v, want [%s] only", got, originA)
		}
	})

	t.Run("a_then_b_with_overwrite_keeps_b_only", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		st := store.NewSQL(f.Database)
		target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
		outDir := filepath.Join(f.Dir, "out")
		testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
		readmeAbs := filepath.Join(outDir, "README")
		seedRunningProg(t, f, st, "prog-ow")

		testutil.FailErr(t, "announce A", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID: "prog-ow", ObservedURLs: []string{originA}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/README"), AbsPath: readmeAbs, PreExists: false}},
		}))
		testutil.FailErr(t, "write A", os.WriteFile(readmeAbs, []byte("from-A\n"), 0o644))

		sz, mt := statMeta(t, readmeAbs)
		testutil.FailErr(t, "announce B", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID: "prog-ow", ObservedURLs: []string{originB}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
			AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/README"), AbsPath: readmeAbs, PreExists: true, PreSize: sz, PreModTimeUnixNano: mt}},
		}))
		testutil.FailErr(t, "write B", os.WriteFile(readmeAbs, []byte("overwritten-by-B\n"), 0o644))

		_, err := f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "recover", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) { return f.OutputDir, nil }))

		if got := readFileOrigins(t, ctx, st, f.Session, "out/README"); !slices.Equal(got, []string{originB}) {
			t.Fatalf("out/README origins = %v, want [%s] only", got, originB)
		}
	})

	t.Run("same_name_twice_in_one_portion_and_across_two_portions", func(t *testing.T) {
		for _, mode := range []string{"one_portion", "two_portions"} {
			t.Run(mode, func(t *testing.T) {
				f := programtest.New(t, programtest.Options{})
				st := store.NewSQL(f.Database)
				target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
				outDir := filepath.Join(f.Dir, "out")
				testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
				dupAbs := filepath.Join(outDir, "dup.txt")
				progID := "prog-" + mode
				seedRunningProg(t, f, st, progID)

				if mode == "one_portion" {
					testutil.FailErr(t, "announce dup in one portion", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
						ProgramID: progID, ObservedURLs: []string{originA}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
						AnnouncedFiles: []evidence.AnnouncedUnpackFile{
							{File: evidence.FileInRoot("r1", "out/dup.txt"), AbsPath: dupAbs, PreExists: false},
							{File: evidence.FileInRoot("r1", "out/dup.txt"), AbsPath: dupAbs, PreExists: false},
						},
					}))
					testutil.FailErr(t, "write dup", os.WriteFile(dupAbs, []byte("second\n"), 0o644))
				} else {
					testutil.FailErr(t, "announce dup portion 1", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
						ProgramID: progID, ObservedURLs: []string{originA}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
						AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/dup.txt"), AbsPath: dupAbs, PreExists: false}},
					}))
					testutil.FailErr(t, "write first", os.WriteFile(dupAbs, []byte("first\n"), 0o644))
					sz, mt := statMeta(t, dupAbs)
					testutil.FailErr(t, "announce dup portion 2", st.Evidence.RecordProgramPublicationFallback(ctx, target, evidence.ProgramHTTPProvenance{
						ProgramID: progID, ObservedURLs: []string{originA}, UntrustedContent: true, Origins: []evidence.FileOrigin{},
						AnnouncedFiles: []evidence.AnnouncedUnpackFile{{File: evidence.FileInRoot("r1", "out/dup.txt"), AbsPath: dupAbs, PreExists: true, PreSize: sz, PreModTimeUnixNano: mt}},
					}))
					testutil.FailErr(t, "write second", os.WriteFile(dupAbs, []byte("second-longer\n"), 0o644))
				}

				_, err := f.Recorder.InterruptRunning(ctx)
				testutil.FailErr(t, "InterruptRunning", err)
				restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
				testutil.FailErr(t, "recover", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) { return f.OutputDir, nil }))

				if got := readFileOrigins(t, ctx, st, f.Session, "out/dup.txt"); !slices.Equal(got, []string{originA}) {
					t.Fatalf("out/dup.txt origins (%s) = %v, want [%s]", mode, got, originA)
				}
			})
		}
	})
}

func TestRecordBindingFailureInterruptsAndReclaimsSource(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	f.Runtime.ProgressStore = f.ProgressStore()

	// Seed a valid verification objective so BindAdmission produces a non-nil binding.
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Check echo"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "echo hi", "selector": "echo", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare objective mutation", err)
	added, err := f.ProgressStore().Apply(ctx, f.Session, mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply objective mutation", err)
	objID := added.AddedItemIDs[0]
	f.Configure = func(tc *tools.ToolContext) {
		tc.Turn.UserIntentID = "turn-1"
	}

	// Force RecordBinding to fail once without any host restart.
	_, err = f.Database.ExecContext(ctx, `CREATE TRIGGER reject_objective_binding BEFORE INSERT ON event_log WHEN NEW.kind = 'verification_started'
		BEGIN SELECT RAISE(ABORT, 'binding failed'); END`)
	testutil.FailErr(t, "install binding failure trigger", err)

	res, callErr := f.CallArgs(t, ctx, map[string]any{"command": "verify " + objID})
	if callErr == nil || !strings.Contains(callErr.Error(), "binding failed") || res != "" {
		t.Fatalf("expected binding failure, got res=%q err=%v", res, callErr)
	}

	var programID, progState, settledAt, pubState string
	testutil.FailErr(t, "read program row", f.Database.QueryRowContext(ctx,
		`SELECT id, state, COALESCE(settled_at, '') FROM invocation_programs`).Scan(&programID, &progState, &settledAt))
	if progState != "interrupted" || settledAt == "" {
		t.Fatalf("program row after binding failure: state=%q settled_at=%q, want interrupted + non-empty settled_at", progState, settledAt)
	}
	testutil.FailErr(t, "read publication row", f.Database.QueryRowContext(ctx,
		`SELECT state FROM invocation_program_publications WHERE program_id=?`, programID).Scan(&pubState))
	if pubState != "abandoned" {
		t.Fatalf("publication state after binding failure = %q, want abandoned", pubState)
	}

	// Advance two model steps and verify the kept source is reclaimable without restart.
	for i := 1; i <= 2; i++ {
		stepID := fmt.Sprintf("bind-step-%d", i)
		ts := fmt.Sprintf("2099-01-01T00:00:0%dZ", i)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, stepID, f.Session, 300+i, ts)
		testutil.FailErr(t, "seed session entry", err)
		_, err = f.Database.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
			VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`,
			stepID, stepID, f.Session, 300+i, 300+i, ts)
		testutil.FailErr(t, "seed assistant step", err)
	}
	var retained int64
	testutil.FailErr(t, "sum retained", f.Database.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(retained_bytes), 0) FROM invocation_program_outputs WHERE program_id=? AND state='present'`, programID).Scan(&retained))
	if retained > 0 {
		space := f.Recorder.OutputSpace(f.Session, outputspace.Limits{Total: retained + 50, Result: 0, Start: 0})
		testutil.FailErr(t, "connect space", space.Connect(ctx, func(context.Context, string) error { return nil }))
		reservation := space.NewKeptHold()
		testutil.FailErr(t, "kept source should be reclaimable after 2 model steps", reservation.ReserveText(ctx, 100))
		reservation.Close()
	}
}

func newDualStreamUnpackFixture(t *testing.T, archiveRel string) *programtest.Fixture {
	t.Helper()
	return programtest.New(t, programtest.Options{
		Owners: func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			op := command.NativeOperation{
				Tool: "command",
				Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
					return command.NativePrepared{
						Mode: "create-extract-compress-decompress-to-path",
						Invoke: func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
							archiveAbs := filepath.Join(ports.Dir, archiveRel)
							pageAbs := filepath.Join(ports.Dir, "out", "page.txt")
							if err := evidence.AnnounceUnpackFiles(ctx, archiveAbs, []string{pageAbs}); err != nil {
								return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
							}
							if err := os.WriteFile(pageAbs, []byte("from-archive\n"), 0o644); err != nil {
								return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
							}
							if streams.Output != nil {
								_, _ = streams.Output.Write([]byte("stdout-from-unpack\n"))
							}
							if streams.Error != nil {
								_, _ = streams.Error.Write([]byte("stderr-from-unpack\n"))
							}
							return toolcontract.ProducerResult{
								Status:              0,
								Terminal:            toolcontract.ProducerCompleted,
								Complete:            true,
								PublicationEligible: true,
								EffectCertainty:     toolcontract.EffectCompleted,
							}, nil
						},
					}, nil
				},
			}
			return func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				return command.ProgramOwners{Natives: map[string]command.NativeOperation{"tar": op}}, nil
			}
		},
	})
}

func assertAbandonedOutputWithOrigin(t *testing.T, ctx context.Context, f *programtest.Fixture, st *store.Repositories, progID, wantOrigin string) {
	t.Helper()
	if got := readFileOrigins(t, ctx, st, f.Session, "out/page.txt"); !slices.Equal(got, []string{wantOrigin}) {
		t.Fatalf("out/page.txt origins = %v, want [%s]", got, wantOrigin)
	}
	var pubState string
	var materialized, fbCount int
	testutil.FailErr(t, "read publication row", f.Database.QueryRowContext(ctx,
		`SELECT state, materialized FROM invocation_program_publications WHERE program_id=?`, progID).Scan(&pubState, &materialized))
	testutil.FailErr(t, "read fallback count", f.Database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM invocation_program_publication_fallbacks WHERE program_id=?`, progID).Scan(&fbCount))
	if pubState != "abandoned" || materialized != 0 || fbCount != 0 {
		t.Fatalf("publication = (state=%q, materialized=%d, fallbacks=%d), want (abandoned, 0, 0)", pubState, materialized, fbCount)
	}
	pending, err := f.Recorder.ProgramPublicationPending(ctx, f.Session, progID)
	testutil.FailErr(t, "ProgramPublicationPending", err)
	if pending {
		t.Fatalf("ProgramPublicationPending(%s) = true, want false", progID)
	}
	proj, err := f.Recorder.ProjectProgram(ctx, f.Session, progID, 1)
	testutil.FailErr(t, "ProjectProgram", err)
	if len(proj.Program.Outputs) != 0 {
		t.Fatalf("ProjectProgram outputs = %+v, want none", proj.Program.Outputs)
	}
	pubFiles, err := f.Recorder.ProgramOutputPublicationFiles(ctx, f.Session, progID, "")
	testutil.FailErr(t, "ProgramOutputPublicationFiles", err)
	if len(pubFiles) != 0 {
		t.Fatalf("ProgramOutputPublicationFiles = %+v, want none", pubFiles)
	}
	if recovered, recErr := f.Runtime.ReceiptResult(ctx, f.Session, progID); recErr == nil && recovered.Result != "" {
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode ReceiptResult", json.Unmarshal([]byte(recovered.Result), &outcome))
		if len(outcome.Outputs) != 0 || outcome.Stdout != "" || outcome.Stderr != "" {
			t.Fatalf("ReceiptResult(%s) exposed outputs: %+v", progID, outcome)
		}
	}
	for _, ext := range []string{".stdout", ".stderr"} {
		if _, statErr := os.Stat(filepath.Join(f.OutputDir, progID+ext)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no public output file %s%s, got stat err %v", progID, ext, statErr)
		}
	}
}

func TestArchiveUnpackFallbackDoesNotPublishIncompleteOutput(t *testing.T) {
	ctx := t.Context()
	const originB = "https://origin-b.example/archive"

	stopPoints := []struct {
		name    string
		trigger string
	}{
		{
			name: "after_first_stream",
			trigger: `CREATE TRIGGER stop_unpack_pub BEFORE INSERT ON invocation_program_outputs
				WHEN NEW.stream = 'stderr'
				BEGIN SELECT RAISE(ABORT, 'stop after first stream'); END`,
		},
		{
			name: "after_second_stream",
			trigger: `CREATE TRIGGER stop_unpack_pub BEFORE INSERT ON invocation_program_outputs
				WHEN NEW.stream = 'detail'
				BEGIN SELECT RAISE(ABORT, 'stop after second stream'); END`,
		},
		{
			name: "after_delivery_window",
			trigger: `CREATE TRIGGER stop_unpack_pub BEFORE UPDATE ON invocation_program_publications
				WHEN NEW.state = 'staged'
				BEGIN SELECT RAISE(ABORT, 'stop after delivery window'); END`,
		},
	}

	for _, sp := range stopPoints {
		for _, restart := range []bool{false, true} {
			mode := "without_restart"
			if restart {
				mode = "after_restart"
			}
			t.Run(sp.name+"_"+mode, func(t *testing.T) {
				f := newDualStreamUnpackFixture(t, "pkg.tar")
				st := store.NewSQL(f.Database)
				target := evidence.ProgramProvenanceTarget{SessionID: f.Session}

				testutil.FailErr(t, "mkdir out", os.MkdirAll(filepath.Join(f.Dir, "out"), 0o755))
				writeTarArchive(t, filepath.Join(f.Dir, "pkg.tar"), map[string]string{"page.txt": "from-archive\n"})

				seedTestProgramRow(t, ctx, f, "seed-370")
				testutil.FailErr(t, "begin seed", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-370"))
				testutil.FailErr(t, "stage seed", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
					ProgramID:        "seed-370",
					ObservedURLs:     []string{originB},
					UntrustedContent: true,
					Origins:          []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "pkg.tar"), URLs: []string{originB}}},
				}))
				testutil.FailErr(t, "commit seed", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-370"))
				testutil.FailErr(t, "materialize seed", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-370"))

				_, err := f.Database.ExecContext(ctx, sp.trigger)
				testutil.FailErr(t, "install stop trigger", err)
				if restart {
					_, err = f.Database.ExecContext(ctx, `CREATE TRIGGER block_abandon_during_crash BEFORE UPDATE ON invocation_program_publications
						WHEN NEW.state = 'abandoned'
						BEGIN SELECT RAISE(ABORT, 'simulated crash before abandon'); END`)
					testutil.FailErr(t, "install crash trigger", err)
				}

				_, callErr := f.Call(t, ctx, "tar -xf pkg.tar -C out")
				if callErr == nil {
					t.Fatalf("expected failure at %s (%s), got nil", sp.name, mode)
				}

				_, err = f.Database.ExecContext(ctx, `DROP TRIGGER stop_unpack_pub`)
				testutil.FailErr(t, "drop stop trigger", err)
				if restart {
					_, err = f.Database.ExecContext(ctx, `DROP TRIGGER block_abandon_during_crash`)
					testutil.FailErr(t, "drop crash trigger", err)
				}

				var progID string
				testutil.FailErr(t, "find unpack program id", f.Database.QueryRowContext(ctx,
					`SELECT id FROM invocation_programs WHERE id <> 'seed-370'`).Scan(&progID))

				restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
				resolver := func(context.Context, string) (string, error) { return f.OutputDir, nil }
				if restart {
					_, err = f.Recorder.InterruptRunning(ctx)
					testutil.FailErr(t, "InterruptRunning", err)
					testutil.FailErr(t, "RecoverProgramPublications (1st)", restarted.RecoverProgramPublications(ctx, resolver))
				}

				assertAbandonedOutputWithOrigin(t, ctx, f, st, progID, originB)

				// A second startup recovery changes nothing.
				var beforeEvidence int
				testutil.FailErr(t, "count evidence before 2nd start", f.Database.QueryRowContext(ctx, `SELECT COUNT(*) FROM evidence_records`).Scan(&beforeEvidence))
				testutil.FailErr(t, "RecoverProgramPublications (2nd)", restarted.RecoverProgramPublications(ctx, resolver))
				var afterEvidence int
				testutil.FailErr(t, "count evidence after 2nd start", f.Database.QueryRowContext(ctx, `SELECT COUNT(*) FROM evidence_records`).Scan(&afterEvidence))
				if afterEvidence != beforeEvidence {
					t.Fatalf("second recovery changed evidence_records count: %d -> %d", beforeEvidence, afterEvidence)
				}
				assertAbandonedOutputWithOrigin(t, ctx, f, st, progID, originB)
			})
		}
	}
}

func publishSeedOrigins(t *testing.T, ctx context.Context, f *programtest.Fixture, st *store.Repositories, progID string, urls []string, origins []evidence.FileOrigin) {
	t.Helper()
	target := evidence.ProgramProvenanceTarget{SessionID: f.Session}
	seedTestProgramRow(t, ctx, f, progID)
	testutil.FailErr(t, "begin "+progID, st.Evidence.BeginProgramPublication(ctx, f.Session, progID))
	testutil.FailErr(t, "stage "+progID, st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
		ProgramID:        progID,
		ObservedURLs:     urls,
		UntrustedContent: len(urls) > 0,
		Origins:          origins,
	}))
	testutil.FailErr(t, "commit "+progID, st.Evidence.CommitProgramPublication(ctx, f.Session, progID))
	testutil.FailErr(t, "materialize "+progID, st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, progID))
}

func newSyncCopyFixture(t *testing.T, invoke func(ctx context.Context, dir string) (toolcontract.ProducerResult, error)) *programtest.Fixture {
	t.Helper()
	return programtest.New(t, programtest.Options{
		Owners: func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			op := command.NativeOperation{
				Tool: "command",
				Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
					return command.NativePrepared{
						Mode: "copy-or-move-files",
						Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
							return invoke(ctx, ports.Dir)
						},
					}, nil
				},
			}
			return func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				return command.ProgramOwners{Natives: map[string]command.NativeOperation{"cp": op}}, nil
			}
		},
	})
}

func completedProducerResult() toolcontract.ProducerResult {
	return toolcontract.ProducerResult{
		Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true,
		PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted,
	}
}

func TestConcurrentCommandOriginRefreshAndPublicationOrder(t *testing.T) {
	ctx := t.Context()
	const (
		oldOrigin = "https://old.example/seed"
		originA   = "https://origin-a.example/fetched"
	)

	t.Run("copy_after_concurrent_fetch_propagates_origin_to_old_and_new_targets", func(t *testing.T) {
		bStarted, aPublished := make(chan struct{}), make(chan struct{})
		f := newSyncCopyFixture(t, func(ctx context.Context, dir string) (toolcontract.ProducerResult, error) {
			record, err := evidence.BeginFileChanges(ctx)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
			}
			close(bStarted)
			<-aPublished
			fetchedAbs := filepath.Join(dir, "fetched.txt")
			data, err := os.ReadFile(fetchedAbs)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
			}
			oldAbs, newAbs := filepath.Join(dir, "old.txt"), filepath.Join(dir, "new.txt")
			if err := os.WriteFile(oldAbs, data, 0o644); err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
			}
			if err := os.WriteFile(newAbs, data, 0o644); err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
			}
			record(
				evidence.FileChange{Kind: evidence.FileWritten, Path: oldAbs, From: []string{fetchedAbs}},
				evidence.FileChange{Kind: evidence.FileWritten, Path: newAbs, From: []string{fetchedAbs}},
			)
			return completedProducerResult(), nil
		})
		st := store.NewSQL(f.Database)
		testutil.FailErr(t, "write old.txt", os.WriteFile(filepath.Join(f.Dir, "old.txt"), []byte("old\n"), 0o644))
		publishSeedOrigins(t, ctx, f, st, "seed-old", []string{oldOrigin}, []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "old.txt"), URLs: []string{oldOrigin}}})

		bDone := make(chan error, 1)
		go func() { _, err := f.Call(t, ctx, "cp fetched.txt old.txt"); bDone <- err }()
		<-bStarted
		testutil.FailErr(t, "write fetched.txt", os.WriteFile(filepath.Join(f.Dir, "fetched.txt"), []byte("from-A\n"), 0o644))
		publishSeedOrigins(t, ctx, f, st, "prog-a-fetch", []string{originA}, []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "fetched.txt"), URLs: []string{originA}}})
		close(aPublished)

		testutil.FailErr(t, "command B", <-bDone)
		for _, name := range []string{"old.txt", "new.txt"} {
			if got := readFileOrigins(t, ctx, st, f.Session, name); !slices.Equal(got, []string{originA}) {
				t.Fatalf("%s origins = %v, want [%s]", name, got, originA)
			}
		}
	})

	t.Run("overwrite_after_concurrent_origin_clears_older_origin", func(t *testing.T) {
		bStarted, aPublished := make(chan struct{}), make(chan struct{})
		f := programtest.New(t, programtest.Options{
			Owners: func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				waitOp := command.NativeOperation{
					Tool: "command",
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
						return command.NativePrepared{
							Mode: "read-only",
							Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
								close(bStarted)
								<-aPublished
								return completedProducerResult(), nil
							},
						}, nil
					},
				}
				cpOp := command.NativeOperation{
					Tool: "command",
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
						return command.NativePrepared{
							Mode: "copy-or-move-files",
							Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
								record, err := evidence.BeginFileChanges(ctx)
								if err != nil {
									return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
								}
								targetAbs := filepath.Join(ports.Dir, "target.txt")
								if err := os.WriteFile(targetAbs, []byte("local-B\n"), 0o644); err != nil {
									return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
								}
								record(evidence.FileChange{Kind: evidence.FileWritten, Path: targetAbs})
								return completedProducerResult(), nil
							},
						}, nil
					},
				}
				return func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
					return command.ProgramOwners{Natives: map[string]command.NativeOperation{"cat": waitOp, "cp": cpOp}}, nil
				}
			},
		})
		st := store.NewSQL(f.Database)
		bDone := make(chan error, 1)
		go func() { _, err := f.Call(t, ctx, "cat; cp local target.txt"); bDone <- err }()
		select {
		case <-bStarted:
		case err := <-bDone:
			t.Fatalf("command B exited before waitOp started: %v", err)
		}
		testutil.FailErr(t, "write target.txt", os.WriteFile(filepath.Join(f.Dir, "target.txt"), []byte("from-A\n"), 0o644))
		publishSeedOrigins(t, ctx, f, st, "prog-a-before", []string{originA}, []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "target.txt"), URLs: []string{originA}}})
		close(aPublished)

		testutil.FailErr(t, "command B", <-bDone)
		if got := readFileOrigins(t, ctx, st, f.Session, "target.txt"); len(got) != 0 {
			t.Fatalf("target.txt origins after later local overwrite = %v, want empty", got)
		}
	})

	t.Run("overwrite_before_concurrent_origin_preserves_newer_origin_on_publish", func(t *testing.T) {
		bWrote, aPublished := make(chan struct{}), make(chan struct{})
		f := newSyncCopyFixture(t, func(ctx context.Context, dir string) (toolcontract.ProducerResult, error) {
			record, err := evidence.BeginFileChanges(ctx)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectNone}, err
			}
			targetAbs := filepath.Join(dir, "target.txt")
			if err := os.WriteFile(targetAbs, []byte("local-B\n"), 0o644); err != nil {
				return toolcontract.ProducerResult{Status: 1, EffectCertainty: toolcontract.EffectUnknown}, err
			}
			record(evidence.FileChange{Kind: evidence.FileWritten, Path: targetAbs})
			close(bWrote)
			<-aPublished
			return completedProducerResult(), nil
		})
		st := store.NewSQL(f.Database)
		testutil.FailErr(t, "write target.txt", os.WriteFile(filepath.Join(f.Dir, "target.txt"), []byte("old\n"), 0o644))
		publishSeedOrigins(t, ctx, f, st, "seed-target-old", []string{oldOrigin}, []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "target.txt"), URLs: []string{oldOrigin}}})

		bDone := make(chan error, 1)
		go func() { _, err := f.Call(t, ctx, "cp local target.txt"); bDone <- err }()
		<-bWrote
		testutil.FailErr(t, "write target.txt from A", os.WriteFile(filepath.Join(f.Dir, "target.txt"), []byte("from-A\n"), 0o644))
		publishSeedOrigins(t, ctx, f, st, "prog-a-after", []string{originA}, []evidence.FileOrigin{{File: evidence.FileInRoot("r1", "target.txt"), URLs: []string{originA}}})
		close(aPublished)

		testutil.FailErr(t, "command B", <-bDone)
		if got := readFileOrigins(t, ctx, st, f.Session, "target.txt"); !slices.Equal(got, []string{originA}) {
			t.Fatalf("target.txt origins after concurrent newer origin = %v, want [%s]", got, originA)
		}
	})
}

func stageTwoStreamProgramForRecovery(t *testing.T, ctx context.Context) (*programtest.Fixture, string, string) {
	t.Helper()
	f := programtest.New(t, programtest.Options{})
	_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_program_publication BEFORE UPDATE ON invocation_program_publications
		WHEN NEW.state = 'committed'
		BEGIN SELECT RAISE(ABORT, 'provenance write failed'); END`)
	testutil.FailErr(t, "install publication failure", err)

	if _, err := f.Call(t, ctx, "printf 'healthy-out\\n'; printf 'healthy-err\\n' >&2"); err == nil {
		t.Fatal("expected publication failure before materialization")
	}
	_, err = f.Database.ExecContext(ctx, `DROP TRIGGER reject_program_publication`)
	testutil.FailErr(t, "drop publication failure", err)

	var programID string
	testutil.FailErr(t, "read program id", f.Database.QueryRowContext(ctx, `SELECT id FROM invocation_programs`).Scan(&programID))
	var blobJSON string
	testutil.FailErr(t, "read stdout blob json", f.Database.QueryRowContext(ctx,
		`SELECT blob_json FROM invocation_program_outputs WHERE program_id = ? AND stream = 'stdout' AND execution_id IS NULL`,
		programID).Scan(&blobJSON))
	var blob blobstore.Blob
	testutil.FailErr(t, "decode stdout blob json", json.Unmarshal([]byte(blobJSON), &blob))
	blobPath := filepath.Join(f.Runtime.Blobs.Root, filepath.FromSlash(blob.Rel))
	return f, programID, blobPath
}

func TestRecoverProgramPublicationDamagedVsUnreadableOutputs(t *testing.T) {
	ctx := t.Context()

	t.Run("proven_damaged_ends_as_recorded_result_while_siblings_publish", func(t *testing.T) {
		f, programID, stdoutBlobPath := stageTwoStreamProgramForRecovery(t, ctx)
		testutil.FailErr(t, "corrupt stdout blob", os.WriteFile(stdoutBlobPath, []byte("corrupt-zstd-payload"), 0o600))

		resolver := func(_ context.Context, _ string) (string, error) { return f.OutputDir, nil }
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "first recovery", restarted.RecoverProgramPublications(ctx, resolver))

		stderrBody, err := os.ReadFile(filepath.Join(f.OutputDir, programID+".stderr"))
		testutil.FailErr(t, "read sibling stderr", err)
		if string(stderrBody) != "healthy-err\n" {
			t.Fatalf("sibling stderr = %q, want %q", stderrBody, "healthy-err\n")
		}
		if _, err := os.Stat(filepath.Join(f.OutputDir, programID+".stdout")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("damaged stdout should not be published, stat err = %v", err)
		}

		var state, damagedErr string
		var materialized int
		testutil.FailErr(t, "read publication row", f.Database.QueryRowContext(ctx,
			`SELECT state, materialized, damaged_error FROM invocation_program_publications WHERE program_id = ?`,
			programID).Scan(&state, &materialized, &damagedErr))
		if state != "committed" || materialized != 0 || damagedErr == "" {
			t.Fatalf("publication row = state=%q materialized=%d damaged_error=%q, want committed/0/non-empty", state, materialized, damagedErr)
		}
		pending, err := f.Recorder.ProgramPublicationPending(ctx, f.Session, programID)
		testutil.FailErr(t, "check pending", err)
		if pending {
			t.Fatal("damaged publication should no longer be pending")
		}
		recoverable, err := f.Runtime.Provenance.ListRecoverableProgramPublications(ctx, "", 10)
		testutil.FailErr(t, "list recoverable", err)
		if len(recoverable) != 0 {
			t.Fatalf("recoverable publications = %+v, want empty", recoverable)
		}

		testutil.FailErr(t, "second recovery", restarted.RecoverProgramPublications(ctx, resolver))
		var secondDamagedErr string
		testutil.FailErr(t, "re-read damaged_error", f.Database.QueryRowContext(ctx,
			`SELECT damaged_error FROM invocation_program_publications WHERE program_id = ?`,
			programID).Scan(&secondDamagedErr))
		if secondDamagedErr != damagedErr {
			t.Fatalf("second recovery altered damaged_error: %q -> %q", damagedErr, secondDamagedErr)
		}
	})

	t.Run("unreadable_content_stays_open_while_siblings_publish", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 remains readable as root")
		}
		f, programID, stdoutBlobPath := stageTwoStreamProgramForRecovery(t, ctx)
		testutil.FailErr(t, "make stdout blob unreadable", os.Chmod(stdoutBlobPath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(stdoutBlobPath, 0o600) })

		resolver := func(_ context.Context, _ string) (string, error) { return f.OutputDir, nil }
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		items, fault := bootrecovery.SplitItems(restarted.RecoverProgramPublications(ctx, resolver))
		if fault != nil || len(items) != 1 || items[0].ID != programID {
			t.Fatalf("unsettled = %v, fault = %v, want the unreadable output alone", items, fault)
		}

		stderrBody, err := os.ReadFile(filepath.Join(f.OutputDir, programID+".stderr"))
		testutil.FailErr(t, "read sibling stderr", err)
		if string(stderrBody) != "healthy-err\n" {
			t.Fatalf("sibling stderr = %q, want %q", stderrBody, "healthy-err\n")
		}

		var state, damagedErr string
		var materialized int
		testutil.FailErr(t, "read publication row while unreadable", f.Database.QueryRowContext(ctx,
			`SELECT state, materialized, damaged_error FROM invocation_program_publications WHERE program_id = ?`,
			programID).Scan(&state, &materialized, &damagedErr))
		if state != "committed" || materialized != 0 || damagedErr != "" {
			t.Fatalf("unreadable publication row = state=%q materialized=%d damaged_error=%q, want committed/0/empty", state, materialized, damagedErr)
		}
		pending, err := f.Recorder.ProgramPublicationPending(ctx, f.Session, programID)
		testutil.FailErr(t, "check pending while unreadable", err)
		if !pending {
			t.Fatal("unreadable publication must stay pending")
		}

		testutil.FailErr(t, "restore stdout blob permissions", os.Chmod(stdoutBlobPath, 0o600))
		testutil.FailErr(t, "recovery after restore", restarted.RecoverProgramPublications(ctx, resolver))

		stdoutBody, err := os.ReadFile(filepath.Join(f.OutputDir, programID+".stdout"))
		testutil.FailErr(t, "read recovered stdout", err)
		if string(stdoutBody) != "healthy-out\n" {
			t.Fatalf("recovered stdout = %q, want %q", stdoutBody, "healthy-out\n")
		}
		testutil.FailErr(t, "read publication row after recovery", f.Database.QueryRowContext(ctx,
			`SELECT state, materialized, damaged_error FROM invocation_program_publications WHERE program_id = ?`,
			programID).Scan(&state, &materialized, &damagedErr))
		if state != "committed" || materialized != 1 || damagedErr != "" {
			t.Fatalf("recovered publication row = state=%q materialized=%d damaged_error=%q, want committed/1/empty", state, materialized, damagedErr)
		}
	})
}
