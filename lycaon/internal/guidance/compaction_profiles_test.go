package guidance_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// TestCompactionTextsNameCallableWayBackForAllShippedProfiles renders all four
// compaction texts for every shipped profile that can be compacted and verifies
// each names a recovery path that the profile can actually call.
func TestCompactionTextsNameCallableWayBackForAllShippedProfiles(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	recordsDB := recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)

	type compactionCase struct {
		ref  string
		vars map[string]any
		sql  string
	}
	cases := []compactionCase{
		{
			ref:  "compaction/command-exchange-reference",
			vars: map[string]any{"message_id": "msg-1", "records_json": "[]"},
			sql:  "SELECT message_id, part_ord, arguments, body FROM message_parts WHERE message_id = 'msg-1' ORDER BY part_ord",
		},
		{
			ref:  "compaction/context-trimmed",
			vars: nil,
			sql:  "SELECT ord, message_id, role, substr(body, 1, 200) AS start FROM messages ORDER BY ord DESC LIMIT 50",
		},
		{
			ref: guidance.CompactionContinuationRecordRef,
			vars: map[string]any{
				"level":       "references",
				"through_ord": 10,
				"compacted_sources": []map[string]any{
					{"message_id": "msg-1", "tool": "command"},
				},
			},
			sql: "SELECT ord, message_id, role, substr(body, 1, 200) AS start FROM messages ORDER BY ord DESC LIMIT 50",
		},
		{
			ref:  "compaction/tool-result-reference",
			vars: map[string]any{"tool": "read_file", "outcome": "ok", "message_id": "msg-1"},
			sql:  "SELECT message_id, body FROM messages WHERE message_id = 'msg-1'",
		},
	}

	checked := 0
	for _, profile := range profiles.All() {
		checked++
		t.Run(profile.ID, func(t *testing.T) {
			t.Parallel()
			surface := ""
			if profile.ID == toolcontract.CoordinatorProfileID {
				surface = "implement_investigate"
			}
			authority, err := surfacecatalog.AdmittedCommandAuthority(profiles, profile.ID, surface, false)
			testutil.FailErr(t, "admitted command authority for "+profile.ID, err)
			recordReach := sandbox.ProfileReach(profile, nil, authority.Scope, nil, nil, recordrelations.Topology{
				IsWorker: profile.ID != toolcontract.CoordinatorProfileID,
			})

			var offered []string
			if profile.ToolAllowed(toolreach.ProgramTool) {
				offered = append(offered, toolreach.ProgramTool)
			}
			if profile.ToolAllowed("recall") {
				offered = append(offered, "recall")
			}
			turn := toolreach.Offered(offered)
			if profile.ToolAllowed(toolreach.ProgramTool) {
				table := toolreach.NewProgramTable(
					map[string]bool{"sqlite3": true},
					map[string]map[string]bool{"sqlite3": {"query": true}},
				).WithRecordsDatabase(recordsDB).WithRecordRelations(func(rel, _ string) bool {
					return recordReach.CanRead(recordrelations.Name(rel))
				})
				turn = turn.WithProgramTable(table)
			}

			canSQLite := turn.RecordsDatabase(recordrelations.Messages) != ""
			canRecall := turn.Status("recall") == toolreach.Callable
			if !canSQLite && !canRecall {
				return
			}

			for _, tc := range cases {
				text, err := guidance.RenderGuidanceWithReach(t.Context(), turn, tc.ref, tc.vars)
				testutil.FailErr(t, "render "+tc.ref, err)
				namesSQLite := strings.Contains(text, "sqlite3 -readonly "+recordsDB)
				namesRecall := strings.Contains(text, "recall(")
				if canSQLite {
					if !namesSQLite {
						t.Errorf("%s %s: expected sqlite3 query against %s, got:\n%s", profile.ID, tc.ref, recordsDB, text)
					}
					if namesRecall {
						t.Errorf("%s %s: named recall() even though sqlite3 is available:\n%s", profile.ID, tc.ref, text)
					}
					words := []string{"sqlite3", "-readonly", recordsDB, tc.sql}
					if !shell.CanRun(t.Context(), words, recordReach) {
						t.Errorf("%s %s: profile cannot actually run %q", profile.ID, tc.ref, tc.sql)
					}
				} else if canRecall {
					if namesSQLite {
						t.Errorf("%s %s: named sqlite3 without command/records reach:\n%s", profile.ID, tc.ref, text)
					}
					if !namesRecall && tc.ref != guidance.CompactionContinuationRecordRef {
						t.Errorf("%s %s: expected recall() recovery path, got:\n%s", profile.ID, tc.ref, text)
					}
				}
			}
		})
	}
	if checked == 0 {
		t.Fatal("no shipped profiles loaded")
	}
}
