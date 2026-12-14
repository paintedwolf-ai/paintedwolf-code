package hitl

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Guidance and the gated call are read from the one place each checkpoint
// kind records them, whatever else the row carries.
func TestCheckpointReadsFollowTheKind(t *testing.T) {
	for _, kind := range append(api.AllCheckpointKindValues(), "unknown") {
		for _, withResult := range []bool{false, true} {
			for _, withContent := range []bool{false, true} {
				for _, withPayloadCall := range []bool{false, true} {
					row := StoredCheckpoint{Kind: kind, Payload: map[string]any{}, Args: map[string]any{"tool_call_id": "from-args"}}
					if withResult {
						row.Result = &DecisionResult{Comments: "tool guidance"}
					}
					if withContent {
						row.ContentResult = &ContentApplyResolve{Guidance: "content guidance"}
					}
					if withPayloadCall {
						row.Payload["tool_call_id"] = "call-1"
					}
					wantGuidance, wantCall := "", ""
					switch kind {
					case api.CheckpointKindToolApproval:
						if withResult {
							wantGuidance = "tool guidance"
						}
						if withPayloadCall {
							wantCall = "call-1"
						}
					case api.CheckpointKindContentApply:
						if withContent {
							wantGuidance = "content guidance"
						}
					}
					if got := rejectionGuidance(row); got != wantGuidance {
						t.Fatalf("kind %q result=%v content=%v: guidance %q, want %q", kind, withResult, withContent, got, wantGuidance)
					}
					if got := checkpointToolCallID(row); got != wantCall {
						t.Fatalf("kind %q payload call=%v: call %q, want %q", kind, withPayloadCall, got, wantCall)
					}
				}
			}
		}
	}
}

// Every resolution round-trips through the one stored shape; any other shape
// is refused rather than guessed.
func TestCheckpointResultStoredShape(t *testing.T) {
	for _, absent := range []sql.NullString{
		{Valid: false},
		{String: "", Valid: true},
		{String: "   \t\n ", Valid: true},
	} {
		gotResult, gotContent, err := decodeCheckpointResult(absent)
		if err != nil || gotResult != nil || gotContent != nil {
			t.Fatalf("absent %+v: got %v/%v err=%v, want nil/nil/nil", absent, gotResult, gotContent, err)
		}
	}
	results := []*DecisionResult{nil, {Approved: true, Comments: "ok"}}
	contents := []*ContentApplyResolve{nil, {Guidance: "edit"}}
	for _, result := range results {
		for _, content := range contents {
			stored, err := checkpointResultJSON(result, content)
			testutil.FailErr(t, "checkpointResultJSON failed", err)
			gotResult, gotContent, err := decodeCheckpointResult(stored)
			if err != nil || (gotResult == nil) != (result == nil) || (gotContent == nil) != (content == nil) {
				t.Fatalf("round trip %v/%v: %v/%v %v", result, content, gotResult, gotContent, err)
			}
			if result != nil && (gotResult.Approved != result.Approved || gotResult.Comments != result.Comments) {
				t.Fatalf("round trip tool payload = %+v, want %+v", gotResult, result)
			}
			if content != nil && gotContent.Guidance != content.Guidance {
				t.Fatalf("round trip content payload = %+v, want %+v", gotContent, content)
			}
		}
	}
	for _, shape := range []string{
		`{"approved":true,"comments":"bare"}`,
		`null`,
		`[]`,
		`"tool"`,
		`123`,
		`true`,
		`{"tool":{"approved":true}}{}`,
		`{"tool":{"approved":true}} null`,
		`{"tool":{"approved":true}} 1`,
		`{"tool":{"approved":true}} trailing`,
	} {
		if _, _, err := decodeCheckpointResult(sql.NullString{String: shape, Valid: true}); err == nil {
			t.Fatalf("shape %s was read", shape)
		}
	}
}

// Every retained 1.0.2 fixture upgrades cleanly and reads wrapped checkpoint
// result_json values without rewriting the stored column.
func TestReleased102FixturesReadWrappedCheckpointResultWithoutRewrite(t *testing.T) {
	const corpusRoot = "../../testdata/upgrade-corpus"
	entries, err := os.ReadDir(corpusRoot)
	testutil.FailErr(t, "list upgrade corpus", err)
	var fixtures []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "1.0.2") {
			continue
		}
		if _, statErr := os.Stat(filepath.Join(corpusRoot, entry.Name(), "store.db")); statErr == nil {
			fixtures = append(fixtures, entry.Name())
		}
	}
	if len(fixtures) == 0 {
		t.Fatal("no retained 1.0.2 upgrade corpus fixtures found")
	}
	const (
		toolWrapped    = `{"tool":{"Approved":true,"Comments":"released-tool-wrapped"}}`
		contentWrapped = `{"content_apply":{"guidance":"released-content-wrapped"}}`
	)
	for _, version := range fixtures {
		t.Run(version, func(t *testing.T) {
			raw, readErr := os.ReadFile(filepath.Join(corpusRoot, version, "store.db"))
			testutil.FailErr(t, "read fixture store", readErr)
			storePath := filepath.Join(t.TempDir(), "store.db")
			testutil.FailErr(t, "copy fixture store", os.WriteFile(storePath, raw, 0o600))

			// Seed wrapped 1.0.2 checkpoint rows before upgrade.
			rawDB, openErr := sql.Open("sqlite", storePath)
			testutil.FailErr(t, "open raw fixture sqlite", openErr)
			var sessionID, projectID string
			testutil.FailErr(t, "select fixture session", rawDB.QueryRowContext(
				t.Context(), `SELECT id, project_id FROM sessions LIMIT 1`,
			).Scan(&sessionID, &projectID))
			insertSQL := `INSERT INTO checkpoints (id, session_id, project_dir, kind, status, type, title, description, tool_name, path, result_json, created_at, resolved_at, project_id)
VALUES (?, ?, '', ?, 'approved', 'approve', 'fixture', '', 'bash', '', ?, '2026-04-01T00:00:00Z', '2026-04-01T00:00:01Z', ?)`
			_, err := rawDB.ExecContext(t.Context(), insertSQL, "cp-tool-"+version, sessionID, string(api.CheckpointKindToolApproval), toolWrapped, projectID)
			testutil.FailErr(t, "insert tool checkpoint", err)
			_, err = rawDB.ExecContext(t.Context(), insertSQL, "cp-content-"+version, sessionID, string(api.CheckpointKindContentApply), contentWrapped, projectID)
			testutil.FailErr(t, "insert content checkpoint", err)
			testutil.FailErr(t, "close raw fixture sqlite", rawDB.Close())

			upgraded, upErr := db.OpenWithOptions(t.Context(), storePath, db.UpgradeHooks{
				Before: func(context.Context, db.UpgradeSource, migrations.Plan) error {
					return nil
				},
			}, db.StoreOptions{FastTestSync: true})
			testutil.FailErr(t, "upgrade fixture store", upErr)
			t.Cleanup(func() { _ = upgraded.Close() })

			hitlStore := NewSQLStore(upgraded)
			gotTool, err := hitlStore.Get(t.Context(), "cp-tool-"+version)
			testutil.FailErr(t, "get upgraded tool checkpoint", err)
			if gotTool == nil || gotTool.Result == nil || !gotTool.Result.Approved || gotTool.Result.Comments != "released-tool-wrapped" || gotTool.ContentResult != nil {
				t.Fatalf("upgraded tool checkpoint = %+v, want approved tool result", gotTool)
			}
			gotContent, err := hitlStore.Get(t.Context(), "cp-content-"+version)
			testutil.FailErr(t, "get upgraded content checkpoint", err)
			if gotContent == nil || gotContent.ContentResult == nil || gotContent.ContentResult.Guidance != "released-content-wrapped" || gotContent.Result != nil {
				t.Fatalf("upgraded content checkpoint = %+v, want content_apply result", gotContent)
			}

			// Verify stored result_json bytes were not rewritten by upgrade or read.
			for id, wantRaw := range map[string]string{
				"cp-tool-" + version:    toolWrapped,
				"cp-content-" + version: contentWrapped,
			} {
				var storedRaw string
				testutil.FailErr(t, "read raw result_json", upgraded.QueryRowContext(
					t.Context(), `SELECT result_json FROM checkpoints WHERE id = ?`, id,
				).Scan(&storedRaw))
				if storedRaw != wantRaw {
					t.Fatalf("checkpoint %s result_json rewritten: got %q, want %q", id, storedRaw, wantRaw)
				}
			}
		})
	}
}
