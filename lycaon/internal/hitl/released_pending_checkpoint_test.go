package hitl_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A card of any kind that waits for a call of a stopped host ends when the store
// opens again: the person sees it closed, and nothing is left to approve.
func TestReleasedStoreEndsCardsWhoseCallEnded(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	released, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	ctx := t.Context()
	var project, session string
	testutil.FailErr(t, "read session", released.QueryRowContext(ctx, `SELECT project_id, id FROM sessions ORDER BY id LIMIT 1`).Scan(&project, &session))

	at := time.Now().UTC().Format(time.RFC3339Nano)
	before := "one\n"
	var cards []string
	for _, tool := range toolcontract.RetiredEditors() {
		for _, kind := range api.AllCheckpointKindValues() {
			id := tool + "-" + string(kind)
			payload := map[string]any{"tool_call_id": id}
			if kind == api.CheckpointKindContentApply {
				plan, err := hitl.CompileContentApplyPlan(hitl.ContentApplyPayload{Tool: tool, ToolCallID: id, Path: "notes.txt", Before: &before, After: "two\n"})
				testutil.FailErr(t, "compile released plan", err)
				payload = map[string]any{"content_apply_plan": plan}
			}
			encoded, err := json.Marshal(payload)
			testutil.FailErr(t, "encode payload", err)
			_, err = released.ExecContext(ctx, `INSERT INTO invocation_receipts
(id,project_id,session_id,tool_call_id,tool_name,contract_digest,args_digest,owner,lifecycle,reversibility,evidence_policy,recovery_policy,status,started_at)
VALUES (?,?,?,?,?,'contract','args','filesystem','effect_attempt','reversible','attempt','abandon','running',?)`, id, project, session, id, tool, at)
			testutil.FailErr(t, "seed running call", err)
			_, err = released.ExecContext(ctx, `INSERT INTO checkpoints(id,session_id,project_id,kind,status,tool_name,path,args_json,files_json,payload_json,result_json,created_at)
VALUES (?,?,?,?,'pending',?,'notes.txt','{}','[]',?,'',?)`, id, session, project, string(kind), tool, string(encoded), at)
			testutil.FailErr(t, "seed waiting card", err)
			cards = append(cards, id)
		}
	}
	testutil.FailErr(t, "close released store", released.Close())

	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(ctx, path))
	store, err := db.Open(path)
	testutil.FailErr(t, "open upgraded store", err)
	t.Cleanup(func() { _ = store.Close() })
	calls := invocation.NewSQLRecorder(store)
	_, err = calls.InterruptRunning(ctx)
	testutil.FailErr(t, "settle calls of the stopped host", err)
	recorder := authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(store)}}
	checkpoints := hitl.NewCheckpoints(hitl.NewSQLStore(store), nil, recorder)
	checkpoints.SetInvocationTerminalCheck(calls.AllToolCallsEnded)
	testutil.FailErr(t, "restore pending checkpoints", checkpoints.RestorePending(ctx))
	for _, id := range cards {
		card, err := checkpoints.PollCheckpoint(ctx, id)
		testutil.FailErr(t, "read card "+id, err)
		if card.Status != hitl.DecisionStatusCanceled || card.ResolvedBy != authzledger.ResolvedByHostStop {
			t.Errorf("%s = %s by %s, want ended by the host", id, card.Status, card.ResolvedBy)
		}
	}
}
