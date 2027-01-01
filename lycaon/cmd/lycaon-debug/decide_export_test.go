package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// exportFixture is a store with one coordinator session, one worker leg, and
// the receipts their turns wrote.
type exportFixture struct {
	handle  *db.Store
	path    string
	root    *api.Session
	worker  *api.Session
	started time.Time
}

func newExportFixture(t *testing.T) exportFixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	handle := testdbfixture.OpenPath(t, path)
	testdbseed.InsertProjectRoot(t, handle, testdbseed.DefaultProjectID, t.TempDir())
	_, err := handle.ExecContext(ctx, `UPDATE projects SET name = 'flask' WHERE id = ?`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "name project", err)
	st := store.NewSQL(handle)
	root, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	f := exportFixture{handle: handle, path: path, root: root, started: time.Now().UTC().Add(-time.Minute)}
	testutil.FailErr(t, "append coordinator turns", st.Transcript.AppendMessages(ctx, root.ID,
		api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "rewrite the version field in package.json"},
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "c1", Name: "read", Args: map[string]any{"path": "package.json"}},
			{ID: "c2", Name: "request_tools", Args: map[string]any{"need": "edit a JSON field with jq_edit", "requests": []any{"#process", "web_search"}}},
		}},
		api.Message{ID: "a2", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "c3", Name: "jq_edit", Args: map[string]any{}},
			{ID: "c4", Name: "skills_read", Args: map[string]any{"name": "release-notes"}},
		}},
		api.Message{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "thanks"},
		api.Message{ID: "a3", Role: api.MessageRoleAssistant, Content: "You're welcome."},
	))
	f.worker, err = st.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "implement", Prompt: "search the web for the changelog format"})
	testutil.FailErr(t, "create worker", err)
	testutil.FailErr(t, "append worker leg", st.Transcript.AppendMessages(ctx, f.worker.ID,
		api.Message{ID: "w1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c5", Name: "web_search", Args: map[string]any{"query": "keep a changelog"}}}},
	))
	f.turn(t, root.ID, "complete")
	f.turn(t, f.worker.ID, "complete")
	f.llmCall(t, root.ID, "qwen3.8-27b")
	f.llmCall(t, f.worker.ID, "gemma-4-31b-it")
	return f
}

func (f exportFixture) turn(t *testing.T, sessionID, status string) {
	t.Helper()
	at := f.started.Format(time.RFC3339Nano)
	_, err := f.handle.ExecContext(t.Context(), `INSERT INTO turns (id, session_id, project_id, origin, input_json, status, created_at, updated_at, progressed_at)
		VALUES (?, ?, ?, 'user', '', ?, ?, ?, ?)`, "turn-"+sessionID, sessionID, testdbseed.DefaultProjectID, status, at, at, at)
	testutil.FailErr(t, "insert turn", err)
}

func (f exportFixture) llmCall(t *testing.T, sessionID, model string) {
	t.Helper()
	_, err := f.handle.ExecContext(t.Context(), `INSERT INTO llm_calls (id, session_id, model, caller, status, started_at) VALUES (?, ?, ?, 'coordinator', 'reported', ?)`,
		"call-"+sessionID, sessionID, model, f.started.Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert llm call", err)
}

func (f exportFixture) receipt(t *testing.T, sessionID, opening, state, decisions string) {
	t.Helper()
	_, err := store.NewSQL(f.handle).Turns.PutTurnLoadReceipt(t.Context(), store.TurnLoadReceipt{
		SessionID: sessionID, OpeningMessageID: opening, Trigger: store.TurnLoadTriggerTurn, SurfaceID: "implement_investigate",
		StateJSON: state, Decisions: decisions, Standing: "{}", Abstained: true, Reason: string(decide.AbstainEngineDisabled), CreatedAt: time.Now().UTC(),
	})
	testutil.FailErr(t, "put receipt", err)
}

// rowSchemaValidator compiles scripts/bialy/row.schema.json, the shape the
// offline trainer reads, so the exporter cannot drift from it.
func rowSchemaValidator(t *testing.T) *jsonschema.Schema {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "bialy", "row.schema.json"))
	testutil.FailErr(t, "resolve row schema", err)
	f, err := os.Open(path) // #nosec G304 -- repository schema
	testutil.FailErr(t, "open row schema", err)
	defer func() { _ = f.Close() }()
	doc, err := jsonschema.UnmarshalJSON(f)
	testutil.FailErr(t, "decode row schema", err)
	compiler := jsonschema.NewCompiler()
	testutil.FailErr(t, "add row schema", compiler.AddResource(path, doc))
	schema, err := compiler.Compile(path)
	testutil.FailErr(t, "compile row schema", err)
	return schema
}

func exportRows(t *testing.T, dbPath string, extra ...string) []decideRow {
	t.Helper()
	out := filepath.Join(t.TempDir(), "rows.jsonl")
	testutil.FailErr(t, "export", runDecideExport(append([]string{"--db", dbPath, "--out", out}, extra...)))
	raw, err := os.ReadFile(out) // #nosec G304 -- test temp file
	testutil.FailErr(t, "read rows", err)
	schema := rowSchemaValidator(t)
	var rows []decideRow
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(line))
		testutil.FailErr(t, "decode row for schema", err)
		testutil.FailErr(t, "row matches row.schema.json", schema.Validate(instance))
		var row decideRow
		testutil.FailErr(t, "decode row", json.Unmarshal(line, &row))
		rows = append(rows, row)
	}
	return rows
}

func TestDecideExportWritesCoordinatorAndWorkerRows(t *testing.T) {
	f := newExportFixture(t)
	candidates := `"floor":["read","request_tools"],"candidates":{"loadable":["jq_edit","web_search","command"]}`
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"rewrite the version field in package.json","surface":"implement_investigate"}`, "{"+candidates+"}")
	f.receipt(t, f.root.ID, "u2", `{"host":"coordinator","user":"thanks"}`, `{"floor":["read"]}`)
	msgs, err := db.New(f.handle).ListSessionMessages(t.Context(), f.worker.ID)
	testutil.FailErr(t, "list worker messages", err)
	workerOpening := msgs[0].ID
	f.receipt(t, f.worker.ID, workerOpening, `{"host":"worker","user":"search the web for the changelog format","surface":"implement"}`, "{"+candidates+"}")

	rows := exportRows(t, f.path)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want the coordinator and worker turns (the receipt without candidates is skipped): %+v", len(rows), rows)
	}
	coord, worker := rows[0], rows[1]
	if coord.Schema != rowSchema || coord.Host != "coordinator" || coord.Project != "flask" || coord.Model != "qwen3.8-27b" || coord.Partial {
		t.Fatalf("coordinator row = %+v", coord)
	}
	if !slices.Equal(coord.Labels.Tools, []string{"jq_edit"}) || coord.Labels.Kind == nil || *coord.Labels.Kind != "change" {
		t.Fatalf("coordinator labels = %+v, want loadable tools [jq_edit] and kind change", coord.Labels)
	}
	if len(coord.Labels.Requests) != 1 || !slices.Equal(coord.Labels.Requests[0].Exact, []string{"jq_edit"}) || !slices.Equal(coord.Labels.Requests[0].After, []string{"jq_edit"}) {
		t.Fatalf("requests = %+v", coord.Labels.Requests)
	}
	if !slices.Equal(coord.Labels.RequestedGroups, []string{"#process"}) || !slices.Equal(coord.Labels.RequestedNames, []string{"web_search"}) || !slices.Equal(coord.Labels.Skills, []string{"release-notes"}) {
		t.Fatalf("requested = %+v", coord.Labels)
	}
	if coord.Engine.State != "abstained" || !slices.Equal(coord.Offered.Loadable, []string{"jq_edit", "web_search", "command"}) {
		t.Fatalf("engine/offered = %+v / %+v", coord.Engine, coord.Offered)
	}
	if worker.Host != "worker" || worker.RootSession != f.root.ID || worker.Model != "gemma-4-31b-it" || !slices.Equal(worker.Labels.Tools, []string{"web_search"}) {
		t.Fatalf("worker row = %+v", worker)
	}

	roots := filepath.Join(t.TempDir(), "roots.txt")
	testutil.FailErr(t, "write roots", os.WriteFile(roots, []byte("someone-else\n"), 0o600))
	if got := exportRows(t, f.path, "--roots", roots); len(got) != 0 {
		t.Fatalf("--roots kept %d rows from sessions outside it", len(got))
	}
}

func TestDecideExportKeepsOnlyTheNeedsOfAnIncompleteTurn(t *testing.T) {
	f := newExportFixture(t)
	_, err := f.handle.ExecContext(t.Context(), `UPDATE turns SET status = 'failed' WHERE session_id = ?`, f.root.ID)
	testutil.FailErr(t, "fail turn", err)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"rewrite"}`, `{"floor":[],"candidates":{"loadable":["jq_edit"]}}`)
	rows := exportRows(t, f.path)
	if len(rows) != 1 || !rows[0].Partial || len(rows[0].Labels.Tools) != 0 || len(rows[0].Labels.Requests) != 1 || rows[0].Labels.Kind != nil {
		t.Fatalf("rows = %+v, want one partial row carrying only its request", rows)
	}
}

func TestDecideExportDistinguishesMissingCandidatesFromCorruptDecisions(t *testing.T) {
	exporter := rowExporter{}
	err := exporter.export(t.Context(), db.ListTurnReceiptContextsRow{ID: 42, DecisionsJson: `{"candidates":`})
	var syntaxError *json.SyntaxError
	if !errors.As(err, &syntaxError) || exporter.noCandidates != 0 {
		t.Fatalf("corrupt decisions: error=%v skipped=%d", err, exporter.noCandidates)
	}
	err = exporter.export(t.Context(), db.ListTurnReceiptContextsRow{ID: 43, DecisionsJson: `{}`})
	testutil.FailErr(t, "export receipt without candidates", err)
	if exporter.noCandidates != 1 {
		t.Fatalf("receipts without candidates=%d, want 1", exporter.noCandidates)
	}
}

func TestFallbackToolUseExportsWithoutSyntheticRequests(t *testing.T) {
	decision := turnload.Decision{Abstained: true, Failure: turnload.RankingUnavailable}
	engine := receiptEngine(db.ListTurnReceiptContextsRow{Abstained: 1}, &decision)
	if engine.State != "abstained" || len(engine.Preloaded) != 0 {
		t.Fatalf("engine = %+v", engine)
	}
	calls, err := json.Marshal([]api.ToolCall{{ID: "call", Name: "task", Args: map[string]any{}}})
	testutil.FailErr(t, "encode calls", err)
	labels, found := observedLabels([]db.ListSessionMessagesRow{
		{ID: "u", Role: "user"},
		{ID: "a", Role: "assistant", ToolCallsJson: sql.NullString{String: string(calls), Valid: true}},
	}, "u", []string{"task", "web_search"})
	if !found || !slices.Equal(labels.Tools, []string{"task"}) || len(labels.Requests) != 0 || len(labels.RequestedNames) != 0 {
		t.Fatalf("direct tool observations = %+v, found=%v", labels, found)
	}
}

func TestACommandThatChangesAFileIsAChange(t *testing.T) {
	calls, err := json.Marshal([]api.ToolCall{{ID: "call", Name: "command", Args: map[string]any{"command": "sed -i s/a/b/ a.go"}}})
	testutil.FailErr(t, "encode calls", err)
	for want, changed := range map[string]bool{turnload.KindRun: false, turnload.KindChange: true} {
		result, err := json.Marshal(api.ToolResult{Tool: "command", ToolCallID: "call", FilesChanged: &changed})
		testutil.FailErr(t, "encode result", err)
		labels, found := observedLabels([]db.ListSessionMessagesRow{
			{ID: "u", Role: "user"},
			{ID: "a", Role: "assistant", ToolCallsJson: sql.NullString{String: string(calls), Valid: true}},
			{ID: "r", Role: "tool", ToolResultJson: sql.NullString{String: string(result), Valid: true}},
		}, "u", []string{"command"})
		if !found || labels.Kind == nil || *labels.Kind != want {
			t.Errorf("with files changed %t: labels = %+v, want kind %s", changed, labels, want)
		}
	}
	lost, err := json.Marshal(api.ToolResult{Tool: "command", ToolCallID: "call", FilesChangedUnknown: true})
	testutil.FailErr(t, "encode the lost result", err)
	labels, found := observedLabels([]db.ListSessionMessagesRow{
		{ID: "u", Role: "user"},
		{ID: "a", Role: "assistant", ToolCallsJson: sql.NullString{String: string(calls), Valid: true}},
		{ID: "r", Role: "tool", ToolResultJson: sql.NullString{String: string(lost), Valid: true}},
	}, "u", []string{"command"})
	if !found || labels.Kind != nil {
		t.Errorf("with the record of the changes lost: labels = %+v, want no kind", labels)
	}
}

func assertExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected exit code %d error, got nil", want)
	}
	var coded exitCodeError
	if !errors.As(err, &coded) || coded.code != want {
		t.Fatalf("error = %v, want exitCodeError{code: %d}", err, want)
	}
}

func captureDecideExportStdout(t *testing.T, args []string) ([]byte, error) {
	t.Helper()
	tmp, err := os.CreateTemp(t.TempDir(), "decide-export-stdout-*")
	testutil.FailErr(t, "create stdout capture file", err)
	defer func() {
		_ = tmp.Close()
	}()
	origStdout := os.Stdout
	os.Stdout = tmp
	defer func() {
		os.Stdout = origStdout
	}()
	runErr := runDecideExport(args)
	_, err = tmp.Seek(0, 0)
	testutil.FailErr(t, "rewind stdout capture file", err)
	data, err := io.ReadAll(tmp)
	testutil.FailErr(t, "read stdout capture file", err)
	return data, runErr
}

func TestDecideExportPreservesInputsAcrossOutputsAndAliases(t *testing.T) {
	for _, outFlag := range []string{"--out", "--retention", "--requests"} {
		t.Run(outFlag, func(t *testing.T) {
			modes := []string{
				"same_path",
				"rel_vs_abs",
				"cleaned_path",
				"symlink_output",
				"symlink_input",
				"symlink_parent_alias",
				"hardlink",
				"sidecar_wal",
				"sidecar_shm",
				"sidecar_journal",
				"resolved_sidecar_journal",
				"roots_same",
				"roots_symlink_input",
				"roots_hardlink",
			}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					f := newExportFixture(t)
					f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)
					beforeDB, err := os.ReadFile(f.path)
					testutil.FailErr(t, "read db before", err)

					rootsPath := filepath.Join(t.TempDir(), "roots.txt")
					origRoots := []byte(f.root.ID + "\n")
					testutil.FailErr(t, "write roots", os.WriteFile(rootsPath, origRoots, 0o600))

					dbArg := f.path
					rootsArg := ""
					var outArg string
					var watchedPath string
					var watchedBefore []byte

					switch mode {
					case "same_path":
						outArg = f.path
					case "rel_vs_abs":
						wd, err := os.Getwd()
						testutil.FailErr(t, "getwd", err)
						rel, err := filepath.Rel(wd, f.path)
						testutil.FailErr(t, "rel", err)
						outArg = rel
					case "cleaned_path":
						sub := filepath.Join(filepath.Dir(f.path), "sub")
						testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o700))
						outArg = filepath.Join(sub, "..", filepath.Base(f.path))
					case "symlink_output":
						link := filepath.Join(t.TempDir(), "db-link.db")
						testutil.FailErr(t, "symlink db", os.Symlink(f.path, link))
						outArg = link
					case "symlink_input":
						link := filepath.Join(t.TempDir(), "input-db-link.db")
						testutil.FailErr(t, "symlink input db", os.Symlink(f.path, link))
						dbArg = link
						outArg = f.path
					case "symlink_parent_alias":
						symParent := filepath.Join(t.TempDir(), "sym-parent")
						testutil.FailErr(t, "symlink parent", os.Symlink(filepath.Dir(f.path), symParent))
						outArg = filepath.Join(symParent, filepath.Base(f.path))
					case "hardlink":
						link := filepath.Join(filepath.Dir(f.path), "db-hardlink.db")
						testutil.FailErr(t, "hardlink db", os.Link(f.path, link))
						outArg = link
					case "sidecar_wal":
						outArg = f.path + "-wal"
					case "sidecar_shm":
						outArg = f.path + "-shm"
					case "sidecar_journal":
						journal := f.path + "-journal"
						watchedPath = journal
						watchedBefore = []byte("rollback-journal-sentinel")
						testutil.FailErr(t, "write journal", os.WriteFile(journal, watchedBefore, 0o600))
						outArg = journal
					case "resolved_sidecar_journal":
						link := filepath.Join(t.TempDir(), "input-db-link.db")
						testutil.FailErr(t, "symlink input db", os.Symlink(f.path, link))
						journal := f.path + "-journal"
						watchedPath = journal
						watchedBefore = []byte("resolved-journal-sentinel")
						testutil.FailErr(t, "write journal", os.WriteFile(journal, watchedBefore, 0o600))
						dbArg = link
						outArg = journal
					case "roots_same":
						rootsArg = rootsPath
						outArg = rootsPath
					case "roots_symlink_input":
						link := filepath.Join(t.TempDir(), "roots-in-link.txt")
						testutil.FailErr(t, "symlink roots", os.Symlink(rootsPath, link))
						rootsArg = link
						outArg = rootsPath
					case "roots_hardlink":
						link := filepath.Join(filepath.Dir(rootsPath), "roots-hardlink.txt")
						testutil.FailErr(t, "hardlink roots", os.Link(rootsPath, link))
						rootsArg = rootsPath
						outArg = link
					}

					args := []string{"--db", dbArg, outFlag, outArg}
					if rootsArg != "" {
						args = append(args, "--roots", rootsArg)
					}
					stdout, runErr := captureDecideExportStdout(t, args)
					assertExitCode(t, runErr, 2)
					if len(stdout) != 0 {
						t.Fatalf("expected zero stdout on refusal, got %d bytes", len(stdout))
					}

					afterDB, err := os.ReadFile(f.path)
					testutil.FailErr(t, "read db after", err)
					if !bytes.Equal(beforeDB, afterDB) {
						t.Fatalf("store.db modified on refused %s/%s (%d -> %d bytes)", outFlag, mode, len(beforeDB), len(afterDB))
					}
					afterRoots, err := os.ReadFile(rootsPath)
					testutil.FailErr(t, "read roots after", err)
					if !bytes.Equal(origRoots, afterRoots) {
						t.Fatalf("roots file modified on refused %s/%s", outFlag, mode)
					}
					if watchedPath != "" {
						afterWatched, err := os.ReadFile(watchedPath)
						testutil.FailErr(t, "read watched sidecar after", err)
						if !bytes.Equal(watchedBefore, afterWatched) {
							t.Fatalf("sidecar %s modified on refused %s/%s", watchedPath, outFlag, mode)
						}
					}
				})
			}
		})
	}
}

func TestDecideExportRejectsDuplicateOutputsAndPreservesExistingSentinels(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)

	t.Run("duplicate_nonexistent_and_cleaned", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o700))
		out := filepath.Join(dir, "dup.jsonl")
		cleaned := sub + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "dup.jsonl"
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", out, "--retention", cleaned})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("duplicate output file should not be created, stat err = %v", err)
		}
	})

	t.Run("duplicate_existing_hardlink_preserves_content", func(t *testing.T) {
		dir := t.TempDir()
		orig := filepath.Join(dir, "existing.jsonl")
		sentinel := []byte("existing-sentinel-bytes\n")
		testutil.FailErr(t, "write sentinel", os.WriteFile(orig, sentinel, 0o600))
		hard := filepath.Join(dir, "existing-hard.jsonl")
		testutil.FailErr(t, "hardlink", os.Link(orig, hard))
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--retention", orig, "--requests", hard})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		got, err := os.ReadFile(orig)
		testutil.FailErr(t, "read sentinel", err)
		if !bytes.Equal(sentinel, got) {
			t.Fatalf("sentinel modified: got %q, want %q", got, sentinel)
		}
	})

	t.Run("duplicate_symlink_parent_alias_rejected", func(t *testing.T) {
		realDir := t.TempDir()
		symParent := filepath.Join(t.TempDir(), "sym-parent")
		testutil.FailErr(t, "symlink parent", os.Symlink(realDir, symParent))
		stdout, runErr := captureDecideExportStdout(t, []string{
			"--db", f.path,
			"--out", filepath.Join(realDir, "dup.jsonl"),
			"--requests", filepath.Join(symParent, "dup.jsonl"),
		})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		if _, err := os.Stat(filepath.Join(realDir, "dup.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("duplicate symlink-parent output should not be created")
		}
	})

	t.Run("preexisting_sentinel_preserved_before_invalid_later_target", func(t *testing.T) {
		dir := t.TempDir()
		sentinelPath := filepath.Join(dir, "sentinel.jsonl")
		sentinel := []byte("SENTINEL-MUST-SURVIVE\n")
		testutil.FailErr(t, "write sentinel", os.WriteFile(sentinelPath, sentinel, 0o600))

		// Invalid later target caught in preflight: directory.
		badDir := t.TempDir()
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", sentinelPath, "--retention", badDir})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		got, err := os.ReadFile(sentinelPath)
		testutil.FailErr(t, "read sentinel after dir refusal", err)
		if !bytes.Equal(sentinel, got) {
			t.Fatalf("pre-existing sentinel truncated on directory refusal: got %q", got)
		}

		// Late open failure after earlier output opened non-truncating (deterministic injected open error).
		inputs, err := collectExportInputs(f.path, "", nil)
		testutil.FailErr(t, "collect inputs", err)
		errInjectedLateOpen := errors.New("injected second-output open failure")
		openCalls := 0
		laterPath := filepath.Join(dir, "req.jsonl")
		_, _, openErr := openAndVerifyExportOutputs(inputs, []exportOutputSpec{
			{flag: "--out", path: sentinelPath},
			{flag: "--requests", path: laterPath},
		}, func(path string, appendMode bool) (*os.File, error) {
			openCalls++
			if openCalls == 2 {
				return nil, errInjectedLateOpen
			}
			return openDecideOutput(path, appendMode)
		})
		if openCalls != 2 || !errors.Is(openErr, errInjectedLateOpen) {
			t.Fatalf("openCalls=%d err=%v, want 2 and %v", openCalls, openErr, errInjectedLateOpen)
		}
		got, err = os.ReadFile(sentinelPath)
		testutil.FailErr(t, "read sentinel after late open failure", err)
		if !bytes.Equal(sentinel, got) {
			t.Fatalf("pre-existing sentinel modified on late open failure: got %q", got)
		}
	})
}

func TestDecideExportReservesAbsentSQLiteCompanionsAndAllowsDistinctSibling(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "plain.db")
	testutil.FailErr(t, "write plain db", os.WriteFile(dbPath, []byte("sqlite-placeholder"), 0o600))
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		companion := dbPath + suffix
		if _, err := os.Stat(companion); !os.IsNotExist(err) {
			t.Fatalf("expected companion %q absent before test, stat err = %v", companion, err)
		}
	}
	inputs, err := collectExportInputs(dbPath, "", nil)
	testutil.FailErr(t, "collect inputs with absent companions", err)
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		companion := dbPath + suffix
		_, _, openErr := openAndVerifyExportOutputs(inputs, []exportOutputSpec{
			{flag: "--out", path: companion},
		}, openDecideOutput)
		assertExitCode(t, openErr, 2)
		if _, err := os.Stat(companion); !os.IsNotExist(err) {
			t.Fatalf("refused absent companion %q should not be created, stat err = %v", companion, err)
		}
	}

	// Distinct unrelated sibling succeeds and real DB export reads cleanly.
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)
	sibling := filepath.Join(filepath.Dir(f.path), "unrelated-sibling.jsonl")
	stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", sibling})
	testutil.FailErr(t, "export to unrelated sibling", runErr)
	if len(stdout) != 0 {
		t.Fatalf("expected zero stdout when --out is set, got %d bytes", len(stdout))
	}
	rows := decodeDecideRows(t, sibling)
	if len(rows) != 1 || rows[0].Schema != rowSchema || rows[0].RootSession != f.root.ID {
		t.Fatalf("unexpected exported rows in unrelated sibling: %+v", rows)
	}
}

func decodeDecideRows(t *testing.T, path string) []decideRow {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read decide rows", err)
	var rows []decideRow
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row decideRow
		testutil.FailErr(t, "unmarshal decide row", json.Unmarshal(line, &row))
		rows = append(rows, row)
	}
	return rows
}

func TestDecideExportPreservesInterveningAndActualPaths(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)

	t.Run("intervening_creation_is_never_deleted_or_truncated_on_later_open_failure", func(t *testing.T) {
		dir := t.TempDir()
		racePath := filepath.Join(dir, "intervening.jsonl")
		laterPath := filepath.Join(dir, "req.jsonl")

		inputs, err := collectExportInputs(f.path, "", nil)
		testutil.FailErr(t, "collect inputs", err)
		intervening := []byte("INTERVENING-WRITER-CONTENT\n")
		errInjectedLateOpen := errors.New("injected second-output open failure")
		openCalls := 0
		specs := []exportOutputSpec{
			{flag: "--out", path: racePath},
			{flag: "--requests", path: laterPath},
		}
		// Simulate another process creating racePath after preflight Lstat saw ENOENT
		// and right before openDecideOutput opens it non-truncating, followed by a deterministic later open error.
		_, _, err = openAndVerifyExportOutputs(inputs, specs, func(path string, appendMode bool) (*os.File, error) {
			openCalls++
			if openCalls == 2 {
				return nil, errInjectedLateOpen
			}
			if filepath.Base(path) == "intervening.jsonl" {
				testutil.FailErr(t, "simulate intervening creation", os.WriteFile(path, intervening, 0o600))
			}
			return openDecideOutput(path, appendMode)
		})
		if openCalls != 2 || !errors.Is(err, errInjectedLateOpen) {
			t.Fatalf("openCalls=%d err=%v, want 2 and %v", openCalls, err, errInjectedLateOpen)
		}
		got, readErr := os.ReadFile(racePath)
		testutil.FailErr(t, "intervening file must not be deleted on rollback", readErr)
		if !bytes.Equal(intervening, got) {
			t.Fatalf("intervening file content modified: got %q, want %q", got, intervening)
		}
	})

	t.Run("symlink_parent_dotdot_preserves_actual_opened_roots_not_lexical_sibling", func(t *testing.T) {
		baseDir := t.TempDir()
		nestedSub := filepath.Join(baseDir, "nested", "sub")
		testutil.FailErr(t, "mkdir nested/sub", os.MkdirAll(nestedSub, 0o700))
		symLink := filepath.Join(baseDir, "link")
		testutil.FailErr(t, "symlink to nested/sub", os.Symlink(nestedSub, symLink))

		actualRoots := filepath.Join(baseDir, "nested", "roots.txt")
		actualBytes := []byte(f.root.ID + "\n")
		testutil.FailErr(t, "write actual roots", os.WriteFile(actualRoots, actualBytes, 0o600))

		lexicalSibling := filepath.Join(baseDir, "roots.txt")
		testutil.FailErr(t, "write lexical sibling", os.WriteFile(lexicalSibling, []byte("decoy-sibling\n"), 0o600))

		// Keep raw uncleaned path link/../roots.txt (do NOT use filepath.Join, which cleans .. lexically).
		rawRootsArg := symLink + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "roots.txt"

		// Targeting the actual opened file (nested/roots.txt) MUST be refused and preserved.
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--roots", rawRootsArg, "--out", actualRoots})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout on actual roots conflict, got %d bytes", len(stdout))
		}
		gotActual, err := os.ReadFile(actualRoots)
		testutil.FailErr(t, "read actual roots", err)
		if !bytes.Equal(actualBytes, gotActual) {
			t.Fatalf("actual roots modified: got %q, want %q", gotActual, actualBytes)
		}

		// Targeting the lexically cleaned sibling (baseDir/roots.txt) is a distinct file and MUST succeed.
		stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "--roots", rawRootsArg, "--out", lexicalSibling})
		testutil.FailErr(t, "export to distinct lexical sibling", runErr)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout when --out is set, got %d bytes", len(stdout))
		}
		gotActual, err = os.ReadFile(actualRoots)
		testutil.FailErr(t, "read actual roots after sibling export", err)
		if !bytes.Equal(actualBytes, gotActual) {
			t.Fatalf("actual roots modified during sibling export: got %q", gotActual)
		}
		gotSibling, err := os.ReadFile(lexicalSibling)
		testutil.FailErr(t, "read exported sibling", err)
		if bytes.Contains(gotSibling, []byte("decoy-sibling")) {
			t.Fatalf("decoy content survived in distinct lexical sibling: %q", gotSibling)
		}
		rows := decodeDecideRows(t, lexicalSibling)
		if len(rows) != 1 || rows[0].Schema != rowSchema || rows[0].RootSession != f.root.ID {
			t.Fatalf("expected 1 decoded export row for root %q, got %+v", f.root.ID, rows)
		}
	})
}

func TestDecideExportFailsClosedOnRawPathBoundariesAndSubstitution(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)

	t.Run("untraversable_missing_parent_and_trailing_slash_fail_closed", func(t *testing.T) {
		dir := t.TempDir()
		existing := filepath.Join(dir, "existing.jsonl")
		sentinel := []byte("EXISTING-MUST-NOT-BE-TOUCHED\n")
		testutil.FailErr(t, "write existing sentinel", os.WriteFile(existing, sentinel, 0o600))

		// Raw path literal with absent intermediate directory: missing/../existing.jsonl.
		rawMissingParent := dir + string(os.PathSeparator) + "missing" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "existing.jsonl"
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", rawMissingParent})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout on missing/../existing, got %d bytes", len(stdout))
		}
		got, err := os.ReadFile(existing)
		testutil.FailErr(t, "read existing after missing/..", err)
		if !bytes.Equal(sentinel, got) {
			t.Fatalf("existing sentinel modified by missing/../existing: got %q", got)
		}

		// Trailing slash on missing leaf must not create a file.
		rawTrailingMissing := dir + string(os.PathSeparator) + "trailing-missing.jsonl" + string(os.PathSeparator)
		stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "--out", rawTrailingMissing})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout on trailing slash, got %d bytes", len(stdout))
		}
		if _, err := os.Stat(filepath.Join(dir, "trailing-missing.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("trailing-slash missing leaf should not create a regular file, stat err = %v", err)
		}

		// Trailing slash on existing file must not modify it.
		rawTrailingExisting := existing + string(os.PathSeparator)
		stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "--out", rawTrailingExisting})
		assertExitCode(t, runErr, 2)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout on trailing slash existing, got %d bytes", len(stdout))
		}
		got, err = os.ReadFile(existing)
		testutil.FailErr(t, "read existing after trailing slash", err)
		if !bytes.Equal(sentinel, got) {
			t.Fatalf("existing sentinel modified by trailing slash: got %q", got)
		}

		// Valid symlink/.. parent traversal resolves through the symlink target.
		nestedSub := filepath.Join(dir, "nested", "sub")
		testutil.FailErr(t, "mkdir nested/sub", os.MkdirAll(nestedSub, 0o700))
		symLink := filepath.Join(dir, "link")
		testutil.FailErr(t, "symlink to nested/sub", os.Symlink(nestedSub, symLink))
		rawValidSymDotDot := symLink + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "via-sym.jsonl"
		gotResolved, err := resolveOutputPath(rawValidSymDotDot)
		testutil.FailErr(t, "resolve valid symlink/.. output path", err)
		wantParent, err := filepath.EvalSymlinks(filepath.Join(dir, "nested"))
		testutil.FailErr(t, "eval nested dir", err)
		if wantResolved := filepath.Join(wantParent, "via-sym.jsonl"); gotResolved != wantResolved {
			t.Fatalf("resolveOutputPath(%q) = %q, want %q", rawValidSymDotDot, gotResolved, wantResolved)
		}
	})

	t.Run("normal_relative_filename_and_normal_overwrite_succeed", func(t *testing.T) {
		workDir := t.TempDir()
		t.Chdir(workDir)
		stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", "relative-out.jsonl"})
		testutil.FailErr(t, "relative filename export", runErr)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		first, err := os.ReadFile(filepath.Join(workDir, "relative-out.jsonl"))
		testutil.FailErr(t, "read relative output", err)
		if len(bytes.TrimSpace(first)) == 0 {
			t.Fatalf("expected exported row in relative-out.jsonl")
		}

		// Pre-existing distinct file is cleanly overwritten on valid export.
		overwritePath := filepath.Join(workDir, "overwrite.jsonl")
		testutil.FailErr(t, "seed overwrite", os.WriteFile(overwritePath, []byte("STALE-OVERWRITE-CONTENT\n"), 0o600))
		stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "--out", overwritePath})
		testutil.FailErr(t, "normal overwrite export", runErr)
		if len(stdout) != 0 {
			t.Fatalf("expected zero stdout, got %d bytes", len(stdout))
		}
		overwritten, err := os.ReadFile(overwritePath)
		testutil.FailErr(t, "read overwritten output", err)
		if bytes.Contains(overwritten, []byte("STALE-OVERWRITE-CONTENT")) || len(bytes.TrimSpace(overwritten)) == 0 {
			t.Fatalf("expected stale content replaced with exported row, got %q", overwritten)
		}
	})
}

func TestDecideExportFailsClosedOnSubstitutionAndInputRestat(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)

	t.Run("substituted_existing_output_and_post_open_input_stat_failure_fail_closed", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.jsonl")
		original := []byte("ORIGINAL-OUTPUT\n")
		substituted := []byte("SUBSTITUTED-INODE-CONTENT\n")
		testutil.FailErr(t, "write original", os.WriteFile(target, original, 0o600))

		inputs, err := collectExportInputs(f.path, "", nil)
		testutil.FailErr(t, "collect inputs", err)
		_, _, err = openAndVerifyExportOutputs(inputs, []exportOutputSpec{{flag: "--out", path: target}}, func(path string, appendMode bool) (*os.File, error) {
			replacement := filepath.Join(dir, "replacement.jsonl")
			testutil.FailErr(t, "write replacement", os.WriteFile(replacement, substituted, 0o600))
			testutil.FailErr(t, "substitute target", os.Rename(replacement, path))
			return openDecideOutput(path, appendMode)
		})
		assertExitCode(t, err, 2)
		got, readErr := os.ReadFile(target)
		testutil.FailErr(t, "read substituted target", readErr)
		if !bytes.Equal(substituted, got) {
			t.Fatalf("substituted output must not be truncated: got %q, want %q", got, substituted)
		}

		// Known input disappearing before post-open restat fails closed without truncating output.
		rootsFile := filepath.Join(dir, "roots-vanish.txt")
		testutil.FailErr(t, "write roots", os.WriteFile(rootsFile, []byte(f.root.ID+"\n"), 0o600))
		_, rootsInfo, err := readRoots(rootsFile)
		testutil.FailErr(t, "read roots", err)
		inputsWithRoots, err := collectExportInputs(f.path, rootsFile, rootsInfo)
		testutil.FailErr(t, "collect inputs with roots", err)
		sentinel := filepath.Join(dir, "out-sentinel.jsonl")
		sentinelBytes := []byte("SURVIVES-INPUT-RESTAT-ERROR\n")
		testutil.FailErr(t, "write sentinel", os.WriteFile(sentinel, sentinelBytes, 0o600))
		_, _, err = openAndVerifyExportOutputs(inputsWithRoots, []exportOutputSpec{{flag: "--out", path: sentinel}}, func(path string, appendMode bool) (*os.File, error) {
			testutil.FailErr(t, "remove roots before post-open restat", os.Remove(rootsFile))
			return openDecideOutput(path, appendMode)
		})
		assertExitCode(t, err, 2)
		gotSentinel, readErr := os.ReadFile(sentinel)
		testutil.FailErr(t, "read sentinel after input restat error", readErr)
		if !bytes.Equal(sentinelBytes, gotSentinel) {
			t.Fatalf("sentinel truncated despite post-open input restat failure: got %q", gotSentinel)
		}
	})
}

func TestDecideExportRequiresStrictFlagsAndZeroStdoutOnRejection(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)
	roots := filepath.Join(t.TempDir(), "roots.txt")
	testutil.FailErr(t, "write roots", os.WriteFile(roots, []byte("other-session\n"), 0o600))

	// Missing --db rejected with exit code 2 and zero stdout.
	outMissing := filepath.Join(t.TempDir(), "missing-db.jsonl")
	stdout, runErr := captureDecideExportStdout(t, []string{"--out", outMissing})
	assertExitCode(t, runErr, 2)
	if len(stdout) != 0 {
		t.Fatalf("expected zero stdout when --db omitted, got %d bytes", len(stdout))
	}
	if _, err := os.Stat(outMissing); !os.IsNotExist(err) {
		t.Fatalf("output should not be created when --db omitted")
	}

	// Stray positional before --roots / --out rejected with exit code 2 and zero stdout.
	outStray := filepath.Join(t.TempDir(), "stray.jsonl")
	stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "stray-positional", "--roots", roots, "--out", outStray})
	assertExitCode(t, runErr, 2)
	if len(stdout) != 0 {
		t.Fatalf("expected zero stdout on stray positional, got %d bytes", len(stdout))
	}
	if _, err := os.Stat(outStray); !os.IsNotExist(err) {
		t.Fatalf("output file should not be created on stray positional")
	}

	// Valid filtered export control succeeds and filters out non-matching root.
	outValid := filepath.Join(t.TempDir(), "valid.jsonl")
	stdout, runErr = captureDecideExportStdout(t, []string{"--db", f.path, "--roots", roots, "--out", outValid})
	testutil.FailErr(t, "valid filtered export", runErr)
	if len(stdout) != 0 {
		t.Fatalf("expected zero stdout when --out is provided, got %d bytes", len(stdout))
	}
	raw, err := os.ReadFile(outValid)
	testutil.FailErr(t, "read valid filtered output", err)
	if len(bytes.TrimSpace(raw)) != 0 {
		t.Fatalf("expected 0 filtered rows, got %q", raw)
	}
}
