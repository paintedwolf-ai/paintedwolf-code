package migrations_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
)

func openLocalPortMigrationFixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "local_port_grant.db"))
	testutil.FailErr(t, "open local port fixture", err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE sessions (id TEXT PRIMARY KEY);
INSERT INTO sessions VALUES ('chat-1'), ('chat-2');
CREATE TABLE chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN (
            'generic_grant',
            'socket_chat',
            'direct_ip_chat',
            'local_listen_chat',
            'loopback_connect_chat',
            'ask_quiet'
        )
    ),
    created_at TEXT NOT NULL,
    expires_at TEXT,
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN ('', 'native_approval_authority_v1')),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    PRIMARY KEY (chat_session_id, id)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_chat_grants_id ON chat_grants(id);
CREATE TABLE checkpoints (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    payload_json TEXT,
    authority_format TEXT NOT NULL DEFAULT '',
    authority_digest TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT ''
);
CREATE TABLE approval_operations (
    checkpoint_id TEXT PRIMARY KEY,
    option_json TEXT NOT NULL,
    authority_format TEXT NOT NULL DEFAULT '',
    authority_digest TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT ''
);`)
	testutil.FailErr(t, "create local port fixture schema", err)
	return db
}

type portAllowance struct {
	listenAll  bool
	connectAll bool
	listen     map[int]bool
	connect    map[int]bool
}

func (a portAllowance) permits(port int, listen, connect bool) bool {
	if listen && !a.listenAll && !a.listen[port] {
		return false
	}
	if connect && !a.connectAll && !a.connect[port] {
		return false
	}
	return true
}

func TestLocalPortGrantMigrationRewritesMergesAndPreservesI7Property(t *testing.T) {
	db := openLocalPortMigrationFixture(t)

	// Seed chat_grants:
	// 1. cp-both: listen 8765 + connect 8765 -> MUST merge into 1 grant with listen=true, connect=true.
	// 2. cp-listen: listen [3000, 3001] -> 2 listen-only grants (connect=false).
	// 3. cp-connect: connect [9090] -> 1 connect-only grant (listen=false).
	// 4. cp-any: listen [] (unrestricted) -> 1 listen-only grant on port 0.
	// 5. cp-other: socket_chat and ask_quiet -> preserved untouched.
	listenBoth := `{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[8765],"grant":{"id":"grant_l_8765","scope":"chat","predicate":{"category":"local_listen","pattern":"8765"}}}`
	connectBoth := `{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[8765],"grant":{"id":"grant_c_8765","scope":"chat","predicate":{"category":"loopback_connect","pattern":"8765"}}}`
	listenMulti := `{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[3000,3001],"grant":{"id":"grant_l_multi","scope":"chat","predicate":{"category":"local_listen","pattern":"3000,3001"}}}`
	connectSingle := `{"kind":"loopback_connect_chat","chat_session_id":"chat-2","connect_ports":[9090],"grant":{"id":"grant_c_9090","scope":"chat","predicate":{"category":"loopback_connect","pattern":"9090"}}}`
	listenAny := `{"kind":"local_listen_chat","chat_session_id":"chat-2","grant":{"id":"grant_l_any","scope":"chat","predicate":{"category":"local_listen","pattern":"any"}}}`
	socketDelta := `{"kind":"socket_chat","chat_session_id":"chat-1","grant":{"id":"grant_sock","scope":"chat","predicate":{"category":"socket_path","pattern":"/tmp/a.sock"}}}`
	quietDelta := `{"kind":"ask_quiet","chat_session_id":"chat-1","ask_quiet":{"id":"quiet_1","key":"k","label":"l"}}`

	inserts := []struct {
		chat, id, cp, delta, expires string
	}{
		{"chat-1", "grant_l_8765", "cp-both", listenBoth, "2026-11-01T00:00:00Z"},
		{"chat-1", "grant_c_8765", "cp-both", connectBoth, "2026-11-01T00:00:00Z"},
		{"chat-1", "grant_l_multi", "cp-listen", listenMulti, "2026-11-02T00:00:00Z"},
		{"chat-2", "grant_c_9090", "cp-connect", connectSingle, "2026-11-03T00:00:00Z"},
		{"chat-2", "grant_l_any", "cp-any", listenAny, ""},
		{"chat-1", "grant_sock", "cp-sock", socketDelta, ""},
		{"chat-1", "quiet_1", "cp-q", quietDelta, ""},
	}
	for _, ins := range inserts {
		var exp any
		if ins.expires != "" {
			exp = ins.expires
		}
		_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z', ?)`,
			ins.chat, ins.id, ins.cp, ins.delta, exp)
		testutil.FailErr(t, "insert "+ins.id, err)
	}

	// Seed checkpoint and approval_operation with native_approval_authority_v1 body.
	cpPayload := `{"approval_plan":{"subject":{"kind":"local_listen","title":"Allow local server","targets":[{"kind":"local_listen","label":"8765"}]},"options":[{"id":"opt-chat","authority":[{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[8765],"grant":{"id":"grant_l_8765","scope":"chat","predicate":{"category":"local_listen","pattern":"8765"}}},{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[8765],"grant":{"id":"grant_c_8765","scope":"chat","predicate":{"category":"loopback_connect","pattern":"8765"}}}]}]}}`
	nativeBody := `["native_approval_authority",1,["array",[["object",[[["utf8","authority"],["array",[["object",[[["utf8","chat_session_id"],["utf8","chat-1"]],[["utf8","grant"],["object",[[["utf8","id"],["utf8","grant_l_8765"]],[["utf8","predicate"],["object",[[["utf8","category"],["utf8","local_listen"]],[["utf8","pattern"],["utf8","8765"]]]]],[["utf8","scope"],["utf8","chat"]]]]],[["utf8","kind"],["utf8","local_listen_chat"]],[["utf8","listen_ports"],["array",[["number","8765"]]]]]],["object",[[["utf8","chat_session_id"],["utf8","chat-1"]],[["utf8","connect_ports"],["array",[["number","8765"]]]],[["utf8","grant"],["object",[[["utf8","id"],["utf8","grant_c_8765"]],[["utf8","predicate"],["object",[[["utf8","category"],["utf8","loopback_connect"]],[["utf8","pattern"],["utf8","8765"]]]]],[["utf8","scope"],["utf8","chat"]]]]],[["utf8","kind"],["utf8","loopback_connect_chat"]]]]]]],[["utf8","id"],["utf8","opt-chat"]]]]]]]`
	if !json.Valid([]byte(nativeBody)) {
		t.Fatal("test fixture nativeBody is not valid JSON")
	}
	origSum := sha256.Sum256([]byte(nativeBody))
	origDigest := hex.EncodeToString(origSum[:])

	_, err := db.Exec(`INSERT INTO checkpoints (id, kind, payload_json, authority_format, authority_digest, authority_body) VALUES ('cp-both', 'tool_approval', ?, 'native_approval_authority_v1', ?, ?)`,
		cpPayload, origDigest, nativeBody)
	testutil.FailErr(t, "insert checkpoint", err)

	opOption := `{"id":"opt-chat","authority":[{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[8765],"grant":{"id":"grant_l_8765","scope":"chat","predicate":{"category":"local_listen","pattern":"8765"}}},{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[8765],"grant":{"id":"grant_c_8765","scope":"chat","predicate":{"category":"loopback_connect","pattern":"8765"}}}]}`
	_, err = db.Exec(`INSERT INTO approval_operations (checkpoint_id, option_json, authority_format, authority_digest, authority_body) VALUES ('cp-both', ?, 'native_approval_authority_v1', ?, ?)`,
		opOption, origDigest, nativeBody)
	testutil.FailErr(t, "insert approval_operation", err)

	// Run migration.
	tx, err := db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration tx", err)
	testutil.FailErr(t, "apply LocalPortGrant", migrations.LocalPortGrant().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit migration tx", tx.Commit())

	// Verify cp-both merged into ONE row with listen=true, connect=true, and
	// per-checkpoint identity and expires_at were preserved across every row.
	rows, err := db.Query(`SELECT chat_session_id, id, checkpoint_id, delta_json, COALESCE(expires_at, '') FROM chat_grants`)
	testutil.FailErr(t, "query rewritten chat_grants", err)
	defer func() { _ = rows.Close() }()

	cpBothCount := 0
	cpCounts := map[string]int{}
	wantExpiryByCP := map[string]string{
		"cp-both":    "2026-11-01T00:00:00Z",
		"cp-listen":  "2026-11-02T00:00:00Z",
		"cp-connect": "2026-11-03T00:00:00Z",
		"cp-any":     "",
	}
	byChat := map[string]*portAllowance{
		"chat-1": {listen: map[int]bool{}, connect: map[int]bool{}},
		"chat-2": {listen: map[int]bool{}, connect: map[int]bool{}},
	}
	for rows.Next() {
		var chatID, id, cpID, deltaJSON, expiresAt string
		testutil.FailErr(t, "scan rewritten row", rows.Scan(&chatID, &id, &cpID, &deltaJSON, &expiresAt))
		var delta hitl.ApprovalAuthorityDelta
		testutil.FailErr(t, "unmarshal rewritten delta", json.Unmarshal([]byte(deltaJSON), &delta))
		if string(delta.Kind) == "local_listen_chat" || string(delta.Kind) == "loopback_connect_chat" {
			t.Fatalf("retired kind %q survived in chat_grants row %s", delta.Kind, id)
		}
		if string(delta.Kind) != "generic_grant" || delta.Grant == nil || delta.Grant.Predicate.LocalPort == nil {
			continue
		}
		cpCounts[cpID]++
		if wantExp, ok := wantExpiryByCP[cpID]; ok && expiresAt != wantExp {
			t.Fatalf("checkpoint %s row %s expires_at = %q, want %q", cpID, id, expiresAt, wantExp)
		}
		lp := delta.Grant.Predicate.LocalPort
		if !lp.Valid() {
			t.Fatalf("invalid rewritten local_port on %s: %+v", id, lp)
		}
		if cpID == "cp-both" {
			cpBothCount++
			if lp.Port != 8765 || !lp.Listen || !lp.Connect {
				t.Fatalf("cp-both rewritten local_port = %+v, want {Port:8765 Listen:true Connect:true}", lp)
			}
		}
		allow := byChat[chatID]
		if lp.AnyPort {
			if lp.Listen {
				allow.listenAll = true
			}
			if lp.Connect {
				allow.connectAll = true
			}
		} else {
			if lp.Listen {
				allow.listen[lp.Port] = true
			}
			if lp.Connect {
				allow.connect[lp.Port] = true
			}
		}
	}
	testutil.FailErr(t, "iterate rewritten rows", rows.Err())
	if cpBothCount != 1 || cpCounts["cp-listen"] != 2 || cpCounts["cp-connect"] != 1 || cpCounts["cp-any"] != 1 {
		t.Fatalf("rewritten per-checkpoint counts = %v, want cp-both=1 cp-listen=2 cp-connect=1 cp-any=1", cpCounts)
	}

	// I7 property: rewritten port rows never allow a direction or port the old rows did not.
	oldByChat := map[string]portAllowance{
		"chat-1": {
			listen:  map[int]bool{8765: true, 3000: true, 3001: true},
			connect: map[int]bool{8765: true},
		},
		"chat-2": {
			listenAll: true,
			listen:    map[int]bool{},
			connect:   map[int]bool{9090: true},
		},
	}
	requireSamePortAllowance(t, oldByChat, byChat)

	requireNativeAuthorityRewritten(t, db, origDigest)
	// Verify CHECK constraint refuses both retired kinds afterwards.
	for _, retired := range []string{"local_listen_chat", "loopback_connect_chat"} {
		_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-new', ?, '2026-10-02T00:00:00Z')`,
			"bad_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q", retired)
		}
	}

	// Verify requireAuthorityVocabularyCoverage covers every declared AuthorityDeltaKind.
	covered := map[hitl.AuthorityDeltaKind]bool{
		hitl.AuthorityCurrentAction:    true,
		hitl.AuthorityGrant:            true,
		hitl.AuthorityAskQuiet:         true,
		hitl.AuthorityTrustDestination: true,
	}
	requireAuthorityVocabularyCoverage(t, covered)
}

// requireNativeAuthorityRewritten checks the seeded checkpoint and its operation: neither
// names a retired kind, and each digest belongs to the new body.
func requireNativeAuthorityRewritten(t *testing.T, db *sql.DB, origDigest string) {
	t.Helper()
	// Verify checkpoint payload_json, approval_operation option_json, and native authority_body + digest were rewritten.
	var newCpPayload, newCpBody, newCpDigest, newOpOption, newOpBody, newOpDigest string
	testutil.FailErr(t, "read checkpoint native", db.QueryRow(`SELECT payload_json, authority_body, authority_digest FROM checkpoints WHERE id = 'cp-both'`).Scan(&newCpPayload, &newCpBody, &newCpDigest))
	testutil.FailErr(t, "read op native", db.QueryRow(`SELECT option_json, authority_body, authority_digest FROM approval_operations WHERE checkpoint_id = 'cp-both'`).Scan(&newOpOption, &newOpBody, &newOpDigest))
	if strings.Contains(newCpPayload, "local_listen_chat") || strings.Contains(newCpPayload, "loopback_connect_chat") || !strings.Contains(newCpPayload, `"local_port"`) {
		t.Fatalf("checkpoint payload_json not rewritten: %s", newCpPayload)
	}
	if strings.Contains(newOpOption, "local_listen_chat") || strings.Contains(newOpOption, "loopback_connect_chat") || !strings.Contains(newOpOption, `"local_port"`) {
		t.Fatalf("approval_operation option_json not rewritten: %s", newOpOption)
	}
	if newCpDigest == origDigest || newOpDigest == origDigest {
		t.Fatal("native authority digest did not change after rewrite")
	}
	wantCpSum := sha256.Sum256([]byte(newCpBody))
	if newCpDigest != hex.EncodeToString(wantCpSum[:]) {
		t.Fatalf("checkpoint authority_digest mismatch: got %s, want %x", newCpDigest, wantCpSum)
	}
	wantOpSum := sha256.Sum256([]byte(newOpBody))
	if newOpDigest != hex.EncodeToString(wantOpSum[:]) {
		t.Fatalf("approval_operation authority_digest mismatch: got %s, want %x", newOpDigest, wantOpSum)
	}
}

type legacyPortRow struct {
	chatID       string
	id           string
	checkpointID string
	kind         string
	ports        []int
}

func (r legacyPortRow) deltaJSON() string {
	var pattern string
	if len(r.ports) == 0 {
		pattern = "any"
	} else {
		parts := make([]string, len(r.ports))
		for i, p := range r.ports {
			parts[i] = strconv.Itoa(p)
		}
		pattern = strings.Join(parts, ",")
	}
	payload := map[string]any{
		"kind":            r.kind,
		"chat_session_id": r.chatID,
		"grant": map[string]any{
			"id":    r.id,
			"scope": "chat",
			"predicate": map[string]any{
				"category": strings.TrimSuffix(r.kind, "_chat"),
				"pattern":  pattern,
			},
		},
	}
	if len(r.ports) > 0 {
		if r.kind == "local_listen_chat" {
			payload["listen_ports"] = r.ports
		} else {
			payload["connect_ports"] = r.ports
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func legacyOracleAllows(rows []legacyPortRow, chatID string, port int, wantListen, wantConnect bool) bool {
	var listenOK, connectOK bool
	for _, r := range rows {
		if r.chatID != chatID {
			continue
		}
		matchesPort := len(r.ports) == 0 || slices.Contains(r.ports, port)
		if !matchesPort {
			continue
		}
		switch r.kind {
		case "local_listen_chat":
			listenOK = true
		case "loopback_connect_chat":
			connectOK = true
		}
	}
	return (!wantListen || listenOK) && (!wantConnect || connectOK)
}

func TestLocalPortGrantMigrationRandomizedI7Property(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x55413037, 0x00000017))
	chats := []string{"chat-1", "chat-2"}
	checkpoints := []string{"cp-a", "cp-b", "cp-c", "cp-d"}
	portPool := []int{80, 3000, 3001, 5173, 8080, 8765, 9090}
	probePorts := append(slices.Clone(portPool), 443, 6379, 9999)
	directions := []struct {
		name            string
		listen, connect bool
	}{
		{"listen", true, false},
		{"connect", false, true},
		{"both", true, true},
	}

	for trial := range 50 {
		db := openLocalPortMigrationFixture(t)

		rowCount := 1 + rng.IntN(12)
		seedRows := make([]legacyPortRow, 0, rowCount)
		for i := range rowCount {
			kind := "local_listen_chat"
			if rng.IntN(2) == 1 {
				kind = "loopback_connect_chat"
			}
			var ports []int
			switch rng.IntN(5) {
			case 0:
				// Empty / "any" port list.
				ports = nil
			case 1, 2:
				// Single port.
				ports = []int{portPool[rng.IntN(len(portPool))]}
			default:
				// Multi-port list (2..4 entries, duplicates allowed).
				n := 2 + rng.IntN(3)
				ports = make([]int, n)
				for j := range n {
					ports[j] = portPool[rng.IntN(len(portPool))]
				}
			}
			row := legacyPortRow{
				chatID:       chats[rng.IntN(len(chats))],
				id:           fmt.Sprintf("grant_%d_%d", trial, i),
				checkpointID: checkpoints[rng.IntN(len(checkpoints))],
				kind:         kind,
				ports:        ports,
			}
			seedRows = append(seedRows, row)
			_, err := db.Exec(
				`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
				row.chatID, row.id, row.checkpointID, row.deltaJSON(),
			)
			testutil.FailErr(t, "insert trial row", err)
		}

		tx, err := db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin trial migration tx", err)
		testutil.FailErr(t, "apply LocalPortGrant", migrations.LocalPortGrant().Apply(t.Context(), tx))
		testutil.FailErr(t, "commit trial migration tx", tx.Commit())

		rewritten := readRewrittenLocalPorts(t, db, trial)
		_ = db.Close()

		for _, chatID := range chats {
			for _, port := range probePorts {
				for _, dir := range directions {
					oldOK := legacyOracleAllows(seedRows, chatID, port, dir.listen, dir.connect)
					var newListen, newConnect bool
					for _, lp := range rewritten[chatID] {
						if lp.AnyPort || lp.Port == port {
							if lp.Listen {
								newListen = true
							}
							if lp.Connect {
								newConnect = true
							}
						}
					}
					newOK := (!dir.listen || newListen) && (!dir.connect || newConnect)
					if newOK && !oldOK {
						t.Fatalf("trial %d I7 violation for %s port %d (%s): new allowed=%v, old allowed=%v; seed=%+v rewritten=%+v",
							trial, chatID, port, dir.name, newOK, oldOK, seedRows, rewritten[chatID])
					}
					if oldOK && !newOK {
						t.Fatalf("trial %d coverage lost for %s port %d (%s): new allowed=%v, old allowed=%v; seed=%+v rewritten=%+v",
							trial, chatID, port, dir.name, newOK, oldOK, seedRows, rewritten[chatID])
					}
				}
			}
		}
	}

	// I7 refusal cases: rows with explicit port 0 or missing port (without any_port: true)
	// must be refused by the migration, never silently widened to any_port.
	refusedCases := []struct {
		name  string
		delta string
	}{
		{
			name:  "legacy local_listen_chat port 0",
			delta: `{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[0],"grant":{"id":"bad_l0","scope":"chat","predicate":{"category":"local_listen","pattern":"0"}}}`,
		},
		{
			name:  "legacy loopback_connect_chat port 0",
			delta: `{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[0],"grant":{"id":"bad_c0","scope":"chat","predicate":{"category":"loopback_connect","pattern":"0"}}}`,
		},
		{
			name:  "generic_grant local_port missing port without any_port",
			delta: `{"kind":"generic_grant","grant":{"id":"bad_missing","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"local_port","pattern":"any (listen)","local_port":{"listen":true}}}}`,
		},
		{
			name:  "generic_grant local_port port 0 without any_port",
			delta: `{"kind":"generic_grant","grant":{"id":"bad_zero","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"local_port","pattern":"0 (connect)","local_port":{"port":0,"connect":true}}}}`,
		},
		{
			name:  "generic_grant local_port both any_port and specific port",
			delta: `{"kind":"generic_grant","grant":{"id":"bad_both","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"local_port","pattern":"8080 (listen)","local_port":{"port":8080,"any_port":true,"listen":true}}}}`,
		},
	}
	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			db := openLocalPortMigrationFixture(t)
			_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', 'bad_row', 'cp-bad', ?, '2026-10-01T00:00:00Z')`, tc.delta)
			testutil.FailErr(t, "insert bad row", err)
			tx, err := db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin bad migration tx", err)
			if err := migrations.LocalPortGrant().Apply(t.Context(), tx); err == nil {
				_ = tx.Rollback()
				t.Fatalf("migration unexpectedly accepted %s", tc.name)
			}
			_ = tx.Rollback()
		})
	}
}

// readRewrittenLocalPorts returns the trial's rewritten local_port grants by
// chat, refusing duplicates that should have merged.
func readRewrittenLocalPorts(t *testing.T, db *sql.DB, trial int) map[string][]hitl.LocalPort {
	t.Helper()
	type mergeKey struct {
		chatID, cpID string
		anyPort      bool
		port         int
	}
	seenMerge := map[mergeKey]bool{}
	rewritten := map[string][]hitl.LocalPort{}
	qRows, err := db.Query(`SELECT chat_session_id, id, checkpoint_id, delta_json FROM chat_grants`)
	testutil.FailErr(t, "query trial rewritten rows", err)
	defer qRows.Close()
	for qRows.Next() {
		var chatID, id, cpID, deltaJSON string
		testutil.FailErr(t, "scan trial row", qRows.Scan(&chatID, &id, &cpID, &deltaJSON))
		var delta hitl.ApprovalAuthorityDelta
		testutil.FailErr(t, "unmarshal trial delta", json.Unmarshal([]byte(deltaJSON), &delta))
		if string(delta.Kind) != "generic_grant" || delta.Grant == nil || delta.Grant.Predicate.LocalPort == nil {
			t.Fatalf("trial %d: unexpected rewritten row %s: %s", trial, id, deltaJSON)
		}
		lp := *delta.Grant.Predicate.LocalPort
		if !lp.Valid() || delta.Grant.Predicate.Category != hitl.ApprovalGrantCategoryLocalPort {
			t.Fatalf("trial %d: invalid rewritten local_port %+v (category=%q)", trial, lp, delta.Grant.Predicate.Category)
		}
		mk := mergeKey{chatID: chatID, cpID: cpID, anyPort: lp.AnyPort, port: lp.Port}
		if seenMerge[mk] {
			t.Fatalf("trial %d: duplicate rewritten row for %+v (listen+connect did not merge)", trial, mk)
		}
		seenMerge[mk] = true
		rewritten[chatID] = append(rewritten[chatID], lp)
	}
	testutil.FailErr(t, "iterate trial rows", qRows.Err())
	return rewritten
}

// requireSamePortAllowance fails when a rewritten chat allows a port or
// direction its old rows did not (I7), or loses one they allowed.
func requireSamePortAllowance(t *testing.T, oldByChat map[string]portAllowance, newByChat map[string]*portAllowance) {
	t.Helper()
	probePorts := []int{80, 3000, 3001, 8080, 8765, 9090, 9999}
	directions := []struct {
		name            string
		listen, connect bool
	}{
		{"listen", true, false},
		{"connect", false, true},
		{"both", true, true},
	}
	for chatID, oldAllow := range oldByChat {
		newAllow := newByChat[chatID]
		for _, port := range probePorts {
			for _, dir := range directions {
				oldOK := oldAllow.permits(port, dir.listen, dir.connect)
				newOK := newAllow.permits(port, dir.listen, dir.connect)
				if newOK && !oldOK {
					t.Fatalf("I7 violation for %s port %d (%s): new allowed=%v, old allowed=%v", chatID, port, dir.name, newOK, oldOK)
				}
				if oldOK && !newOK {
					t.Fatalf("coverage lost for %s port %d (%s): new allowed=%v, old allowed=%v", chatID, port, dir.name, newOK, oldOK)
				}
			}
		}
	}
}
