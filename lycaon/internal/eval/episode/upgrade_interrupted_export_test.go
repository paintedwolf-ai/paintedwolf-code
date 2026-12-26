package episode

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestV102CancelledInMiddleBecomesUnknownInReceiptMessageExportAndReplay(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	testutil.FailErr(t, "resolve repo root", err)

	corpusPath := filepath.Join(repoRoot, "lycaon", "testdata", "upgrade-corpus", "1.0.2", "store.db")
	raw, err := os.ReadFile(corpusPath)
	testutil.FailErr(t, "read 1.0.2 store", err)

	captureDir := t.TempDir()
	storePath := filepath.Join(captureDir, "store.db")
	testutil.FailErr(t, "copy 1.0.2 store", os.WriteFile(storePath, raw, 0o600))

	args := map[string]any{"path": "a.txt", "content": "hello"}
	argsDigest, err := invocation.ToolArgsDigest("write", args)
	testutil.FailErr(t, "digest write args", err)

	source, err := sql.Open("sqlite", storePath)
	testutil.FailErr(t, "open 1.0.2 store", err)
	_, err = source.ExecContext(t.Context(), `
		INSERT INTO projects(id,last_opened_at,created_at)
		VALUES('p1','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at)
		VALUES('s1','p1',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO session_entries(id,session_id,ord,resource_kind,resource_id,created_at)
		VALUES
			('m-asst-1','s1',1,'utterance','m-asst-1','2026-01-01T00:00:01Z'),
			('m-tool-1','s1',2,'utterance','m-tool-1','2026-01-01T00:00:02Z'),
			('m-asst-2','s1',3,'utterance','m-asst-2','2026-01-01T00:00:03Z'),
			('m-tool-2','s1',4,'utterance','m-tool-2','2026-01-01T00:00:04Z');`)
	testutil.FailErr(t, "seed session and entries", err)

	toolResult1, err := json.Marshal(map[string]any{
		"content": "interrupted",
		"tool":    "write",
		"invocation": map[string]any{
			"id":              "rcpt-cancel-mid",
			"tool":            "write",
			"tool_call_id":    "tc-1",
			"status":          "interrupted",
			"invoked":         true,
			"recovery_policy": "abandon",
			"failure": map[string]any{
				"code":      "TOOL_OWNER_INTERRUPTED",
				"class":     "interrupted",
				"retryable": true,
			},
		},
	})
	testutil.FailErr(t, "marshal interrupted tool_result_json", err)

	toolResult2, err := json.Marshal(map[string]any{
		"content": "wrote a.txt",
		"tool":    "write",
		"invocation": map[string]any{
			"id":              "rcpt-replay",
			"tool":            "write",
			"tool_call_id":    "tc-2",
			"status":          "completed",
			"invoked":         true,
			"recovery_policy": "abandon",
		},
	})
	testutil.FailErr(t, "marshal replay tool_result_json", err)

	_, err = source.ExecContext(t.Context(), `
		INSERT INTO messages(id,entry_id,session_id,role,content,tool_calls_json,tool_result_json,origin,authority,trust_tier,ord,seq,ts)
		VALUES
			('m-asst-1','m-asst-1','s1','assistant','','[{"id":"tc-1","name":"write","args":{"path":"a.txt","content":"hello"}}]',NULL,'model','none','trusted',1,1,'2026-01-01T00:00:01Z'),
			('m-tool-1','m-tool-1','s1','tool','interrupted',NULL,?,'tool','none','untrusted',2,2,'2026-01-01T00:00:02Z'),
			('m-asst-2','m-asst-2','s1','assistant','','[{"id":"tc-2","name":"write","args":{"path":"a.txt","content":"hello"}}]',NULL,'model','none','trusted',3,3,'2026-01-01T00:00:03Z'),
			('m-tool-2','m-tool-2','s1','tool','wrote a.txt',NULL,?,'tool','none','untrusted',4,4,'2026-01-01T00:00:04Z');`,
		string(toolResult1), string(toolResult2))
	testutil.FailErr(t, "seed messages", err)

	_, err = source.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (
			id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest,
			owner, lifecycle, reversibility, evidence_policy, recovery_policy,
			status, invoked, evidence_kind, failure_code, failure_class, failure_retryable,
			failure_owner_ref, started_at, settled_at
		) VALUES
			('rcpt-cancel-mid','p1','s1','m-asst-1','tc-1','write','cd',?,'filesystem','effect_attempt','reversible','attempt','abandon',
			 'interrupted',1,'user_stop','TOOL_OWNER_INTERRUPTED','interrupted',1,'filesystem','2026-01-01T00:00:01Z','2026-01-01T00:00:02Z'),
			('rcpt-replay','p1','s1','m-asst-2','tc-2','write','cd',?,'filesystem','effect_attempt','reversible','attempt','abandon',
			 'completed',1,'attempt','','',0,'','2026-01-01T00:00:03Z','2026-01-01T00:00:04Z');`,
		argsDigest, argsDigest)
	testutil.FailErr(t, "seed v1.0.2 invocation receipts", err)
	testutil.FailErr(t, "close source store", source.Close())

	testutil.FailErr(t, "upgrade 1.0.2 store", db.UpgradeStaged(t.Context(), storePath))

	upgraded, err := sql.Open("sqlite", storePath)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()

	var ownerStarted, retryable int64
	var invoked sql.NullInt64
	testutil.FailErr(t, "read upgraded receipt", upgraded.QueryRowContext(t.Context(), `
		SELECT owner_started, invoked, failure_retryable
		FROM invocation_receipts WHERE id = 'rcpt-cancel-mid'`,
	).Scan(&ownerStarted, &invoked, &retryable))
	if ownerStarted != 1 || invoked.Valid || retryable != 0 {
		t.Fatalf("upgraded receipt = (owner_started=%d, invoked=%+v, retryable=%d), want (1, NULL, 0)",
			ownerStarted, invoked, retryable)
	}

	var msgInvokedType, msgOwnerStartedType, msgRetryableType string
	testutil.FailErr(t, "read upgraded message copy", upgraded.QueryRowContext(t.Context(), `
		SELECT COALESCE(json_type(tool_result_json, '$.invocation.invoked'), ''),
		       COALESCE(json_type(tool_result_json, '$.invocation.owner_started'), ''),
		       COALESCE(json_type(tool_result_json, '$.invocation.failure.retryable'), '')
		FROM messages WHERE id = 'm-tool-1'`,
	).Scan(&msgInvokedType, &msgOwnerStartedType, &msgRetryableType))
	if msgInvokedType != "" || msgOwnerStartedType != "true" || msgRetryableType != "false" {
		t.Fatalf("upgraded message = (invoked=%q, owner_started=%q, retryable=%q), want ('', 'true', 'false')",
			msgInvokedType, msgOwnerStartedType, msgRetryableType)
	}

	capturesDir := filepath.Join(captureDir, "training-captures")
	testutil.FailErr(t, "mkdir captures", os.Mkdir(capturesDir, 0o700))
	bundleOut := filepath.Join(t.TempDir(), "bundle")
	_, err = WriteBundle(t.Context(), BundleRequest{
		Ledger: storePath, Captures: capturesDir, SessionID: "s1", Out: bundleOut,
	})
	testutil.FailErr(t, "WriteBundle", err)

	ops := readLines(t, filepath.Join(bundleOut, "operations.jsonl"))
	if len(ops) != 2 {
		t.Fatalf("operations count = %d, want 2: %+v", len(ops), ops)
	}
	byID := map[string]map[string]any{}
	for _, op := range ops {
		byID[op["id"].(string)] = op
	}
	cancelledOp := byID["rcpt-cancel-mid"]
	if _, hasInvoked := cancelledOp["invoked"]; hasInvoked || cancelledOp["effect_state"] != "unknown" {
		t.Fatalf("exported cancelled operation = %+v, want invoked omitted and effect_state=unknown", cancelledOp)
	}

	script := `
import json, pathlib, sys
sys.path.insert(0, str(pathlib.Path(sys.argv[1]) / 'scripts' / 'bialy' / 'custom_model'))
import bundle, receipts
b = bundle.Bundle(sys.argv[2])
rec = {"session_id": "s1", "message_id": "m-asst-2"}
call = {"id": "tc-2", "name": "write", "arguments": {"path": "a.txt", "content": "hello"}}
print(json.dumps(receipts.call_facts(b, rec, call, {"write"})))
`
	out, err := exec.CommandContext(t.Context(), "python3", "-c", script, repoRoot, bundleOut).CombinedOutput()
	if err != nil {
		t.Fatalf("python call_facts failed: %v\n%s", err, string(out))
	}
	var facts struct {
		Recorded              bool `json:"recorded"`
		ReplaysUnknownEffects bool `json:"replays_unknown_effects"`
	}
	testutil.FailErr(t, "decode call_facts", json.Unmarshal(out, &facts))
	if !facts.Recorded || !facts.ReplaysUnknownEffects {
		t.Fatalf("replay call_facts = %+v, want recorded=true replays_unknown_effects=true", facts)
	}
}
