package compaction_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	recallQueryCallRE   = regexp.MustCompile("`recall\\(query=\"([^\"]+)\"\\)`")
	recallHistoryCallRE = regexp.MustCompile("`recall\\(history=(\\{[^`]+\\})\\)`")
)

func parseRenderedRecallCall(t *testing.T, line string) map[string]any {
	t.Helper()
	if m := recallQueryCallRE.FindStringSubmatch(line); len(m) == 2 {
		return map[string]any{"query": m[1]}
	}
	if m := recallHistoryCallRE.FindStringSubmatch(line); len(m) == 2 {
		var hist map[string]any
		testutil.FailErr(t, "parse rendered recall history call", json.Unmarshal([]byte(m[1]), &hist))
		return map[string]any{"history": hist}
	}
	t.Fatalf("no executable recall call found on line: %s", line)
	return nil
}

func lineContaining(t *testing.T, text, needle string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "- ") && strings.Contains(line, needle) {
			return line
		}
	}
	t.Fatalf("no source line containing %q in:\n%s", needle, text)
	return ""
}

func seedAndRenderContinuationBeforeReopen(
	t *testing.T,
	recallCtx context.Context,
	dataDir, dbPath, sessionID, otherSessionID, projectID string,
	cmdBody, longBody []string,
	reportBody string,
) string {
	t.Helper()
	firstDB, err := db.OpenWithOptions(t.Context(), dbPath, db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	testutil.FailErr(t, "open initial store", err)

	testdbseed.InsertSessionWithRoot(t, firstDB, sessionID, projectID, dataDir)
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = firstDB.ExecContext(t.Context(), `
		INSERT INTO sessions (id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?1, 'agent')
	`, otherSessionID, projectID, now, now, now)
	testutil.FailErr(t, "insert isolated session", err)

	for _, row := range []struct {
		id, role, kind, content, handlesJSON string
		ord                                  int64
	}{
		{"cmd-1-result", "tool", "", strings.Join(cmdBody, "\n"), `["command#2"]`, 2},
		{"cmd-2-result", "tool", "", strings.Join(longBody, "\n"), `["command#4"]`, 4},
		{"report-5", "assistant", string(api.MessageKindCompletionReport), reportBody, `[]`, 5},
	} {
		testdbseed.InsertSessionEntry(t, firstDB, row.id, sessionID, row.ord)
		_, err := firstDB.ExecContext(t.Context(), `
			INSERT INTO messages (entry_id, id, session_id, role, kind, content, evidence_handles_json, origin, authority, trust_tier, ord, seq, ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'model', 'none', 'untrusted', ?, ?, ?)
		`, row.id, row.id, sessionID, row.role, row.kind, row.content, row.handlesJSON, row.ord, row.ord, now)
		testutil.FailErr(t, "insert canonical message "+row.id, err)
	}

	st := store.NewSQL(firstDB)
	st.SetDataDir(dataDir)
	testutil.FailErr(t, "upsert command#2 evidence", st.Evidence.UpsertEvidenceRecord(t.Context(), sessionID, evidence.Record{
		Handle: "command#2", Kind: "command", Body: cmdBody,
	}))
	testutil.FailErr(t, "upsert command#4 evidence", st.Evidence.UpsertEvidenceRecord(t.Context(), sessionID, evidence.Record{
		Handle: "command#4", Kind: "command", Body: longBody,
	}))

	tx, err := firstDB.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin search index tx", err)
	testutil.FailErr(t, "upsert search index rows", search.NewStore().UpsertRows(t.Context(), tx, []search.IndexRow{
		{
			ID: "ev-cmd-2", ProjectID: projectID, Source: search.SourceTool, HitKind: search.HitKindEvidence,
			SessionID: sessionID, MessageID: "cmd-1-result", Handle: "command#2", Tool: "command", Kind: "command",
			Snippet: cmdBody[0], TS: now,
		},
		{
			ID: "ev-cmd-4", ProjectID: projectID, Source: search.SourceTool, HitKind: search.HitKindEvidence,
			SessionID: sessionID, MessageID: "cmd-2-result", Handle: "command#4", Tool: "command", Kind: "command",
			Snippet: longBody[0], TS: now,
		},
	}))
	testutil.FailErr(t, "commit search index tx", tx.Commit())

	code0 := 0
	record := &messageview.Continuation{
		Format:      messageview.ContinuationFormat,
		ThroughOrd:  5,
		RemovedRows: 3,
		Window:      32768,
		Reason:      "references_only",
		Sources: []messageview.ContinuationSource{
			{
				MessageID: "cmd-1-result", Ord: 2, Tool: "command", Handles: []string{"command#2"},
				Command:   "go test ./inventory",
				Execution: &messageview.ContinuationExecution{ExitCode: &code0, SourceVerdict: "passed", ProgramState: "completed"},
			},
			{
				MessageID: "cmd-2-result", Ord: 4, Tool: "command", Handles: []string{"command#4"},
				Command:   "go test -v ./ledger",
				Execution: &messageview.ContinuationExecution{ExitCode: &code0, SourceVerdict: "passed", ProgramState: "completed"},
			},
			{
				MessageID: "report-5", Ord: 5, Conclusion: reportBody,
			},
		},
	}
	rendered, err := compaction.RenderContinuation(recallCtx, record, true, 0)
	testutil.FailErr(t, "render continuation record", err)
	testutil.FailErr(t, "close initial store before reopen", firstDB.Close())
	return rendered
}

func TestContinuationRecallRoundTripAfterCloseAndReopen(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")

	const (
		sessionID      = "an09-session-1"
		otherSessionID = "an09-session-other"
		projectID      = testdbseed.DefaultProjectID
	)

	cmdBody := []string{
		"=== RUN TestInventoryBalance",
		"--- PASS: TestInventoryBalance (0.01s)",
		"PASS",
	}
	longBody := make([]string, recall.BodyMaxLines+12)
	for i := range longBody {
		longBody[i] = fmt.Sprintf("long-output-line-%03d", i+1)
	}
	reportBody := "Inventory suite passed after schema check; no regressions detected."

	// Phase 1: seed SQLite store, render continuation record, and close DB completely.
	recallCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, recall.ToolName))
	rendered := seedAndRenderContinuationBeforeReopen(t, recallCtx, dataDir, dbPath, sessionID, otherSessionID, projectID, cmdBody, longBody, reportBody)

	// Phase 2: reopen the SQLite store from disk and register the real recall tool.
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall tool on reopened store", native.RegisterRecallTool(reg, recall.NewService(reopenedDB, dataDir)))

	ownerCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	otherCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: otherSessionID, ProjectID: projectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Command result handle round-trip after reopen returns the exact stored body.
	cmd1Args := parseRenderedRecallCall(t, lineContaining(t, rendered, "`command#2`"))
	rawCmd1, err := reg.Run(recallCtx, recall.ToolName, cmd1Args, ownerCtx)
	testutil.FailErr(t, "run recall for command#2 after reopen", err)
	var cmd1Res recall.Result
	testutil.FailErr(t, "decode command#2 recall result", json.Unmarshal([]byte(rawCmd1), &cmd1Res))
	if cmd1Res.Resolution != recall.ResolutionMatched || len(cmd1Res.Hits) != 1 || !reflect.DeepEqual(cmd1Res.Hits[0].Body, cmdBody) {
		t.Fatalf("command#2 round-trip mismatch: %+v", cmd1Res)
	}
	if cmd1Res.Hits[0].BodyTruncated {
		t.Fatalf("short command#2 body unexpectedly marked truncated: %+v", cmd1Res.Hits[0])
	}

	// 2. Completion report (no handle) round-trip via rendered history record call after reopen.
	reportLine := lineContaining(t, rendered, "report-5")
	if strings.Contains(reportLine, `query="handle:`) {
		t.Fatalf("completion report without handle invented a handle query: %s", reportLine)
	}
	reportArgs := parseRenderedRecallCall(t, reportLine)
	rawReport, err := reg.Run(recallCtx, recall.ToolName, reportArgs, ownerCtx)
	testutil.FailErr(t, "run recall for completion report after reopen", err)
	var reportRes recall.Result
	testutil.FailErr(t, "decode completion report recall result", json.Unmarshal([]byte(rawReport), &reportRes))
	if reportRes.Resolution != recall.ResolutionMatched || reportRes.History == nil || reportRes.History.Format != "record" || len(reportRes.History.Entries) != 1 {
		t.Fatalf("completion report round-trip mismatch: %+v", reportRes)
	}
	if !strings.Contains(reportRes.History.Entries[0].Content, reportBody) {
		t.Fatalf("completion report record body missing stored text: %s", reportRes.History.Entries[0].Content)
	}

	// 3. Bounded historical evidence vs canonical record: long command result is bounded
	// at recall.BodyMaxLines with BodyTruncated=true and exposes a canonical record_request.
	cmd2Args := parseRenderedRecallCall(t, lineContaining(t, rendered, "`command#4`"))
	rawCmd2, err := reg.Run(recallCtx, recall.ToolName, cmd2Args, ownerCtx)
	testutil.FailErr(t, "run recall for long command#4 after reopen", err)
	var cmd2Res recall.Result
	testutil.FailErr(t, "decode long command#4 recall result", json.Unmarshal([]byte(rawCmd2), &cmd2Res))
	if cmd2Res.Resolution != recall.ResolutionMatched || len(cmd2Res.Hits) != 1 {
		t.Fatalf("long command#4 round-trip mismatch: %+v", cmd2Res)
	}
	if len(cmd2Res.Hits[0].Body) != recall.BodyMaxLines || !cmd2Res.Hits[0].BodyTruncated {
		t.Fatalf("expected bounded historical evidence (%d lines, truncated=true), got len=%d truncated=%v",
			recall.BodyMaxLines, len(cmd2Res.Hits[0].Body), cmd2Res.Hits[0].BodyTruncated)
	}
	if cmd2Res.Hits[0].Record == nil || cmd2Res.Hits[0].Record.MessageID != "cmd-2-result" || cmd2Res.Hits[0].Record.Format != "record" {
		t.Fatalf("bounded historical evidence missing canonical record_request: %+v", cmd2Res.Hits[0].Record)
	}

	// 4. Wrong-session isolation: another session cannot recall the handle or history record.
	rawOtherHandle, err := reg.Run(recallCtx, recall.ToolName, cmd1Args, otherCtx)
	testutil.FailErr(t, "run handle recall from other session", err)
	var otherHandleRes recall.Result
	testutil.FailErr(t, "decode other-session handle result", json.Unmarshal([]byte(rawOtherHandle), &otherHandleRes))
	if (otherHandleRes.Resolution != recall.ResolutionNoMatchInScope && otherHandleRes.Resolution != recall.ResolutionScopeEmpty) || len(otherHandleRes.Hits) != 0 {
		t.Fatalf("other session leaked handle from isolated session: %+v", otherHandleRes)
	}

	rawOtherReport, err := reg.Run(recallCtx, recall.ToolName, reportArgs, otherCtx)
	testutil.FailErr(t, "run history recall from other session", err)
	var otherReportRes recall.Result
	testutil.FailErr(t, "decode other-session history result", json.Unmarshal([]byte(rawOtherReport), &otherReportRes))
	if (otherReportRes.Resolution != recall.ResolutionNoMatchInScope && otherReportRes.Resolution != recall.ResolutionScopeEmpty) || otherReportRes.History == nil || len(otherReportRes.History.Entries) != 0 {
		t.Fatalf("other session leaked history record from isolated session: %+v", otherReportRes)
	}

	wrongProjectCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: "foreign-project"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	if _, err := reg.Run(recallCtx, recall.ToolName, reportArgs, wrongProjectCtx); err == nil {
		t.Fatal("wrong project caller unexpectedly allowed to read session history")
	}

	// 5. Missing/expired content blob returns truthful degraded resolution with no fabricated body.
	expiredReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall with missing blob dir", native.RegisterRecallTool(expiredReg, recall.NewService(reopenedDB, t.TempDir())))
	rawExpired, err := expiredReg.Run(recallCtx, recall.ToolName, cmd1Args, ownerCtx)
	testutil.FailErr(t, "run recall with missing blob", err)
	var expiredRes recall.Result
	testutil.FailErr(t, "decode missing-blob recall result", json.Unmarshal([]byte(rawExpired), &expiredRes))
	if expiredRes.Resolution != recall.ResolutionExecutorDegraded || len(expiredRes.Issues) == 0 || len(expiredRes.Hits) != 1 || len(expiredRes.Hits[0].Body) != 0 {
		t.Fatalf("missing blob must degrade truthfully without fabricating body: %+v", expiredRes)
	}
}
