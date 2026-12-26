package command_test

import (
	"archive/tar"
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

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

func readFileOrigins(t *testing.T, ctx context.Context, st *store.Repositories, sessionID, projectDir, relPath string) []string {
	t.Helper()
	origins, err := st.Evidence.ExternalCustody(ctx, sessionID, projectDir)
	testutil.FailErr(t, "read external custody", err)
	return origins.Of(relPath)
}

func TestArchiveUnpackFallbackRealStartupOrderAndErrorPath(t *testing.T) {
	ctx := t.Context()
	const (
		originA = "https://origin-a.example/notes"
		originB = "https://origin-b.example/archive"
	)

	for _, format := range []string{"tar", "zip"} {
		t.Run(format+"_startup_recovery_and_per_file_origins", func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			st := store.NewSQL(f.Database)

			outDir := filepath.Join(f.Dir, "out")
			testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
			testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(outDir, "notes.txt"), []byte("from-A\n"), 0o644))
			testutil.FailErr(t, "write plan", os.WriteFile(filepath.Join(outDir, "plan.txt"), []byte("own-plan\n"), 0o644))

			archiveRel := "pkg." + format
			archiveAbs := filepath.Join(f.Dir, archiveRel)
			if format == "tar" {
				writeTarArchive(t, archiveAbs, map[string]string{"page.txt": "from-B\n"})
			} else {
				writeZipArchive(t, archiveAbs, map[string]string{"page.txt": "from-B\n"})
			}

			// Seed initial origins: out/notes.txt from A, pkg.<format> from B, out/plan.txt has no origin.
			target := evidence.ProgramProvenanceTarget{SessionID: f.Session, ProjectDir: f.Dir}
			seedTestProgramRow(t, ctx, f, "seed-prog")
			testutil.FailErr(t, "seed initial origins", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-prog"))
			testutil.FailErr(t, "stage seed origins", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
				ProgramID:        "seed-prog",
				ObservedURLs:     []string{originA, originB},
				UntrustedContent: true,
				Origins: []evidence.FileOrigin{
					{Path: "out/notes.txt", URLs: []string{originA}},
					{Path: archiveRel, URLs: []string{originB}},
				},
			}))
			testutil.FailErr(t, "commit seed origins", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-prog"))
			testutil.FailErr(t, "materialize seed origins", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-prog"))

			// Block staging so the unpack command stops before StageProgramPublication (simulating crash/stop before staging).
			_, err := f.Database.ExecContext(ctx, `CREATE TRIGGER reject_stage_unpack BEFORE UPDATE ON invocation_program_publications
				WHEN NEW.state = 'staged'
				BEGIN SELECT RAISE(ABORT, 'stop before staging'); END`)
			testutil.FailErr(t, "install stage stop trigger", err)

			// Run tar / unzip through the real command runtime.
			cmd := fmt.Sprintf("tar -xf %s -C out", archiveRel)
			if format == "zip" {
				cmd = fmt.Sprintf("unzip -o %s -d out", archiveRel)
			}
			if _, callErr := f.Call(t, ctx, cmd); callErr == nil {
				t.Fatalf("expected staging trigger failure for %s", cmd)
			}
			_, err = f.Database.ExecContext(ctx, `DROP TRIGGER reject_stage_unpack`)
			testutil.FailErr(t, "drop stage stop trigger", err)

			// Verify real startup order: InterruptRunning followed by RecoverProgramPublications.
			_, err = f.Recorder.InterruptRunning(ctx)
			testutil.FailErr(t, "startup InterruptRunning", err)
			restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
			testutil.FailErr(t, "startup RecoverProgramPublications", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
				return f.OutputDir, nil
			}))

			if got := readFileOrigins(t, ctx, st, f.Session, f.Dir, "out/page.txt"); !slices.Equal(got, []string{originB}) {
				t.Fatalf("out/page.txt origins = %v, want [%s]", got, originB)
			}
			if got := readFileOrigins(t, ctx, st, f.Session, f.Dir, "out/notes.txt"); !slices.Equal(got, []string{originA}) {
				t.Fatalf("out/notes.txt origins = %v, want [%s] (must not inherit archive origin)", got, originA)
			}
			if got := readFileOrigins(t, ctx, st, f.Session, f.Dir, "out/plan.txt"); len(got) != 0 {
				t.Fatalf("out/plan.txt origins = %v, want empty (own file)", got)
			}
		})
	}

	t.Run("mid_unpack_stop_leaves_untouched_announced_file_with_prior_origin", func(t *testing.T) {
		f := programtest.New(t, programtest.Options{})
		st := store.NewSQL(f.Database)
		outDir := filepath.Join(f.Dir, "out")
		testutil.FailErr(t, "mkdir out", os.MkdirAll(outDir, 0o755))
		notesAbs := filepath.Join(outDir, "notes.txt")
		pageAbs := filepath.Join(outDir, "page.txt")
		testutil.FailErr(t, "write notes", os.WriteFile(notesAbs, []byte("from-A\n"), 0o644))
		notesInfo, err := os.Lstat(notesAbs)
		testutil.FailErr(t, "lstat notes", err)

		target := evidence.ProgramProvenanceTarget{SessionID: f.Session, ProjectDir: f.Dir}
		seedTestProgramRow(t, ctx, f, "seed-mid")
		testutil.FailErr(t, "seed notes origin", st.Evidence.BeginProgramPublication(ctx, f.Session, "seed-mid"))
		testutil.FailErr(t, "stage seed notes", st.Evidence.StageProgramPublication(ctx, target, evidence.ProgramHTTPProvenance{
			ProgramID:        "seed-mid",
			ObservedURLs:     []string{originA},
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{{Path: "out/notes.txt", URLs: []string{originA}}},
		}))
		testutil.FailErr(t, "commit seed notes", st.Evidence.CommitProgramPublication(ctx, f.Session, "seed-mid"))
		testutil.FailErr(t, "materialize seed notes", st.Evidence.MarkProgramPublicationMaterialized(ctx, f.Session, "seed-mid"))

		// Seed a preparing program with an announced batch containing BOTH notes.txt (pre-existing) and page.txt (new).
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
				{Path: "out/page.txt", AbsPath: pageAbs, URLs: []string{originB}, PreExists: false},
				{Path: "out/notes.txt", AbsPath: notesAbs, URLs: []string{originB}, PreExists: true, PreSize: notesInfo.Size(), PreModTimeUnixNano: notesInfo.ModTime().UnixNano()},
			},
		}))

		// Simulate stopping after writing page.txt, before touching notes.txt.
		testutil.FailErr(t, "write page.txt", os.WriteFile(pageAbs, []byte("from-B\n"), 0o644))

		// Real startup order: InterruptRunning -> RecoverProgramPublications.
		_, err = f.Recorder.InterruptRunning(ctx)
		testutil.FailErr(t, "InterruptRunning", err)
		restarted := &command.ProgramRuntime{Recorder: f.Recorder, Provenance: f.Runtime.Provenance, Blobs: f.Runtime.Blobs}
		testutil.FailErr(t, "RecoverProgramPublications", restarted.RecoverProgramPublications(ctx, func(context.Context, string) (string, error) {
			return f.OutputDir, nil
		}))

		if got := readFileOrigins(t, ctx, st, f.Session, f.Dir, "out/page.txt"); !slices.Equal(got, []string{originB}) {
			t.Fatalf("out/page.txt origins = %v, want [%s]", got, originB)
		}
		if got := readFileOrigins(t, ctx, st, f.Session, f.Dir, "out/notes.txt"); !slices.Equal(got, []string{originA}) {
			t.Fatalf("untouched out/notes.txt origins = %v, want [%s]", got, originA)
		}
	})
}

func TestRecordBindingFailureInterruptsAndReclaimsSource(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})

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
	_, err = f.Database.ExecContext(ctx, `CREATE TRIGGER reject_objective_binding BEFORE INSERT ON invocation_program_objectives
		BEGIN SELECT RAISE(ABORT, 'binding failed'); END`)
	testutil.FailErr(t, "install binding failure trigger", err)

	if res, err := f.CallArgs(t, ctx, map[string]any{
		"command":      "echo hi",
		"objective_id": objID,
		"verification": true,
	}); err == nil || res != "" {
		t.Fatalf("expected binding failure, got res=%q err=%v", res, err)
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
		rel, err := space.ReserveText(ctx, 100)
		testutil.FailErr(t, "kept source should be reclaimable after 2 model steps", err)
		rel()
	}
}
