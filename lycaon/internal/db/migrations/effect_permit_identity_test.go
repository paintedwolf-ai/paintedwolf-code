package migrations

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

const retainedOnceFixture = `{"annotation":"retained","approval_plan":{"id":"plan","action_digest":"semantic-digest","stage":"pre_dial","recommended_option_id":"once","options":[{"id":"once","authority":[{"kind":"socket_permit","session_id":"session","tool_call_id":"actual-call","action_digest":"semantic-digest","sockets":[{"approved_path":"/tmp/fixture.sock","resolved_path":"/tmp/fixture.sock"}]}]}]}}`

func TestEffectPermitMigrationPreservesStructuredIdentity(t *testing.T) {
	got, err := structuredEffectPermitPayload([]byte(retainedOnceFixture))
	testutil.FailErr(t, "migrate structured once identity", err)
	if !bytes.Contains(got, []byte(`"execution_id":""`)) {
		t.Fatalf("missing explicit structured scope: %s", got)
	}
	var before, after map[string]any
	testutil.FailErr(t, "decode original", json.Unmarshal([]byte(retainedOnceFixture), &before))
	testutil.FailErr(t, "decode migrated", json.Unmarshal(got, &after))
	delta := after["approval_plan"].(map[string]any)["options"].([]any)[0].(map[string]any)["authority"].([]any)[0].(map[string]any)
	delete(delta, "execution_id")
	normalized, err := json.Marshal(after)
	testutil.FailErr(t, "encode migrated", err)
	original, err := json.Marshal(before)
	testutil.FailErr(t, "encode original", err)
	if !bytes.Equal(original, normalized) {
		t.Fatal("migration changed plan, semantic grant or model-call identity")
	}
	unchanged, err := structuredEffectPermitPayload([]byte(`{"other":"retained"}`))
	testutil.FailErr(t, "retained unrelated payload", err)
	if unchanged != nil {
		t.Fatal("unrelated payload rewritten")
	}
}

func TestEffectPermitMigrationRefusesUnknownAuthorityShapes(t *testing.T) {
	for name, input := range map[string]string{
		"native review marker":      `{"native_arguments_representation":"operation_arguments_v1"}`,
		"unknown native marker":     `{"native_arguments_representation":"future"}`,
		"native marker null":        `{"native_arguments_representation":null}`,
		"unknown kind":              strings.Replace(retainedOnceFixture, `"socket_permit"`, `"future_permit"`, 1),
		"new control-plane permit":  strings.Replace(retainedOnceFixture, `"socket_permit"`, `"control_plane_permit"`, 1),
		"unknown field":             strings.Replace(retainedOnceFixture, `"kind":"socket_permit"`, `"kind":"socket_permit","future_grant":true`, 1),
		"native identity":           strings.Replace(retainedOnceFixture, `"kind":"socket_permit"`, `"kind":"socket_permit","execution_id":"child"`, 1),
		"empty new identity":        strings.Replace(retainedOnceFixture, `"kind":"socket_permit"`, `"kind":"socket_permit","execution_id":""`, 1),
		"missing parent":            strings.Replace(retainedOnceFixture, `"tool_call_id":"actual-call",`, "", 1),
		"empty options":             `{"approval_plan":{"id":"plan","action_digest":"digest","stage":"pre_dial","recommended_option_id":"once","options":[]}}`,
		"unknown socket":            strings.Replace(retainedOnceFixture, `"approved_path":"/tmp/fixture.sock"`, `"approved_path":"/tmp/fixture.sock","future_path":"/tmp/other.sock"`, 1),
		"wrong socket type":         strings.Replace(retainedOnceFixture, `"approved_path":"/tmp/fixture.sock"`, `"approved_path":42`, 1),
		"socket chat unknown field": strings.Replace(strings.Replace(retainedOnceFixture, `"socket_permit"`, `"socket_chat"`, 1), `"approved_path":"/tmp/fixture.sock"`, `"approved_path":"/tmp/fixture.sock","future_path":"/tmp/other.sock"`, 1),
		"ordinary native identity":  `{"approval_plan":{"id":"plan","action_digest":"digest","stage":"pre_spawn","recommended_option_id":"once","options":[{"id":"once","authority":[{"kind":"current_action","execution_id":"child"}]}]}}`,
		"ordinary unknown field":    `{"approval_plan":{"id":"plan","action_digest":"digest","stage":"pre_spawn","recommended_option_id":"once","options":[{"id":"once","authority":[{"kind":"current_action","future_grant":true}]}]}}`,
		"unknown plan":              strings.Replace(retainedOnceFixture, `"id":"plan"`, `"id":"plan","future_release":true`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := structuredEffectPermitPayload([]byte(input)); err == nil {
				t.Fatal("unknown authority shape accepted")
			}
		})
	}
}

func TestEffectPermitMigrationRollsBackEarlierBatchOnUnknownRow(t *testing.T) {
	database, err := sql.Open("sqlite", t.TempDir()+"/fixture.db")
	testutil.FailErr(t, "open fixture", err)
	defer database.Close()
	_, err = database.Exec(`CREATE TABLE checkpoints(id TEXT PRIMARY KEY,kind TEXT,payload_json TEXT); CREATE TABLE approval_operations(checkpoint_id TEXT PRIMARY KEY); CREATE TABLE chat_grants(id TEXT PRIMARY KEY)`)
	testutil.FailErr(t, "create fixture", err)
	for i := 0; i < 33; i++ {
		id := string(rune('A' + i))
		payload := retainedOnceFixture
		if i == 32 {
			payload = strings.Replace(payload, `"socket_permit"`, `"future_permit"`, 1)
		}
		_, err = database.Exec(`INSERT INTO checkpoints VALUES(?, 'tool_approval', ?)`, id, payload)
		testutil.FailErr(t, "seed fixture", err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration", err)
	if err := migrateEffectPermitIdentity(t.Context(), tx); err == nil {
		t.Fatal("unknown later batch accepted")
	}
	columns := func(q interface {
		QueryRow(string, ...any) *sql.Row
	}) int {
		var n int
		testutil.FailErr(t, "count native authority columns", q.QueryRow(`SELECT count(*) FROM pragma_table_info('checkpoints') WHERE name LIKE 'authority_%'`).Scan(&n))
		return n
	}
	if columns(tx) != 3 {
		t.Fatal("refusal came before the row conversion")
	}
	var inTx string
	testutil.FailErr(t, "read converted first batch inside tx", tx.QueryRow(`SELECT payload_json FROM checkpoints WHERE id='A'`).Scan(&inTx))
	if inTx == retainedOnceFixture || !strings.Contains(inTx, `"execution_id":""`) {
		t.Fatalf("earlier batch was not converted before later refusal: %s", inTx)
	}
	testutil.FailErr(t, "rollback refused migration", tx.Rollback())
	if columns(database) != 0 {
		t.Fatal("refused migration kept its columns")
	}
	var raw string
	testutil.FailErr(t, "read retained first batch", database.QueryRow(`SELECT payload_json FROM checkpoints WHERE id='A'`).Scan(&raw))
	if raw != retainedOnceFixture {
		t.Fatal("refused migration changed earlier checkpoint")
	}

	// Fix row 33 and verify both batches commit their transformed payloads.
	lastID := string(rune('A' + 32))
	_, err = database.Exec(`UPDATE checkpoints SET payload_json = ? WHERE id = ?`, retainedOnceFixture, lastID)
	testutil.FailErr(t, "repair second batch row", err)
	tx, err = database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin valid multi-batch migration", err)
	testutil.FailErr(t, "migrate valid multi-batch rows", migrateEffectPermitIdentity(t.Context(), tx))
	testutil.FailErr(t, "commit valid multi-batch migration", tx.Commit())
	for _, id := range []string{"A", lastID} {
		var migrated string
		testutil.FailErr(t, "read committed row "+id, database.QueryRow(`SELECT payload_json FROM checkpoints WHERE id=?`, id).Scan(&migrated))
		if !strings.Contains(migrated, `"execution_id":""`) {
			t.Fatalf("committed row %s missing structured execution_id: %s", id, migrated)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx, err = database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin cancellation fixture", err)
	if err := migrateEffectPermitIdentity(ctx, tx); err == nil {
		t.Fatal("canceled migration accepted")
	}
	testutil.FailErr(t, "rollback canceled migration", tx.Rollback())
}

func TestEffectPermitMigrationRecognizesActualDirectIPLeaseShape(t *testing.T) {
	const lease = `{"ActionDigest":"semantic-digest","RequestDigest":"requested","ConfinementDigest":"confined","ChatConfinementDigest":"","DeclaredDestinations":["fixture.invalid"],"CommandSummary":"fixture"}`
	input := strings.Replace(retainedOnceFixture, `"kind":"socket_permit"`, `"kind":"direct_ip_permit"`, 1)
	input = strings.Replace(input, `"sockets":[{"approved_path":"/tmp/fixture.sock","resolved_path":"/tmp/fixture.sock"}]`, `"direct_ip_lease":`+lease, 1)
	if _, err := structuredEffectPermitPayload([]byte(input)); err != nil {
		t.Fatalf("actual retained lease rejected: %v", err)
	}
	for name, bad := range map[string]string{
		"future field":     strings.Replace(input, `"RequestDigest":"requested"`, `"RequestDigest":"requested","FutureGrant":true`, 1),
		"wrong field type": strings.Replace(input, `"RequestDigest":"requested"`, `"RequestDigest":42`, 1),
		"incomplete lease": strings.Replace(input, `"RequestDigest":"requested"`, `"RequestDigest":""`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := structuredEffectPermitPayload([]byte(bad)); err == nil {
				t.Fatal("unknown retained direct-IP lease accepted")
			}
		})
	}
}

func TestEffectPermitMigrationRefusesMalformedChatBoundary(t *testing.T) {
	socket := strings.Replace(retainedOnceFixture, `"socket_permit"`, `"socket_chat"`, 1)
	for name, raw := range map[string]string{
		"missing socket":          strings.Replace(socket, `"sockets":[{"approved_path":"/tmp/fixture.sock","resolved_path":"/tmp/fixture.sock"}]`, `"sockets":[]`, 1),
		"missing direct IP lease": strings.Replace(retainedOnceFixture, `"socket_permit"`, `"direct_ip_chat"`, 1),
		"unknown direct IP field": `{"approval_plan":{"id":"plan","action_digest":"digest","stage":"pre_spawn","recommended_option_id":"chat","options":[{"id":"chat","authority":[{"kind":"direct_ip_chat","direct_ip_lease":{"ActionDigest":"digest","RequestDigest":"request","ConfinementDigest":"confined","FutureGrant":true}}]}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := structuredEffectPermitPayload([]byte(raw)); err == nil {
				t.Fatal("malformed retained chat boundary accepted")
			}
		})
	}
}
