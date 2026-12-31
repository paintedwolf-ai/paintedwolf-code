package migrations_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func seedAuthorityKindsFixture(t *testing.T, checkKinds string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "authority-kinds.db"))
	testutil.FailErr(t, "open fixture db", err)
	t.Cleanup(func() { _ = database.Close() })
	_, err = database.Exec(fmt.Sprintf(`
PRAGMA foreign_keys = ON;
CREATE TABLE sessions (id TEXT PRIMARY KEY) STRICT;
INSERT INTO sessions VALUES ('chat-1');

CREATE TABLE chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN (%s)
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
) STRICT;

CREATE TABLE approval_operations (
    checkpoint_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    option_id TEXT NOT NULL,
    option_json TEXT NOT NULL,
    status TEXT NOT NULL,
    committed_at TEXT,
    authority_format TEXT NOT NULL DEFAULT '',
    authority_digest TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT ''
) STRICT;
`, checkKinds))
	testutil.FailErr(t, "create fixture schema", err)
	return database
}

// independentPathOracle evaluates a legacy path delta JSON without sharing code with pathgrant.Covers.
func independentPathOracle(rawDelta, target string, wantWrite bool) bool {
	var d struct {
		Kind        string   `json:"kind"`
		WriteRoots  []string `json:"write_roots"`
		ReadPaths   []string `json:"read_paths"`
		GrantedPath *struct {
			Path  string `json:"path"`
			Write bool   `json:"write"`
			Tree  bool   `json:"tree"`
		} `json:"granted_path"`
		Grant *struct {
			Predicate struct {
				Path *struct {
					Path   string `json:"path"`
					Access string `json:"access"`
					Tree   bool   `json:"tree"`
				} `json:"path"`
			} `json:"predicate"`
		} `json:"grant"`
	}
	if err := json.Unmarshal([]byte(rawDelta), &d); err != nil {
		return false
	}
	atOrUnder := func(root, p string) bool {
		return p == root || strings.HasPrefix(p, strings.TrimRight(root, "/")+"/")
	}
	switch d.Kind {
	case "write_root_chat":
		for _, r := range d.WriteRoots {
			if atOrUnder(r, target) {
				return true
			}
		}
		return false
	case "read_path_chat":
		if wantWrite {
			return false
		}
		for _, r := range d.ReadPaths {
			if target == r {
				return true
			}
		}
		return false
	case "granted_path":
		if d.GrantedPath == nil || (wantWrite && !d.GrantedPath.Write) {
			return false
		}
		if d.GrantedPath.Tree {
			return atOrUnder(d.GrantedPath.Path, target)
		}
		return target == d.GrantedPath.Path
	case "generic_grant":
		if d.Grant == nil || d.Grant.Predicate.Path == nil {
			return false
		}
		p := d.Grant.Predicate.Path
		if wantWrite && p.Access != "write" {
			return false
		}
		if p.Tree {
			return atOrUnder(p.Path, target)
		}
		return target == p.Path
	default:
		return false
	}
}

// independentPortOracle evaluates a legacy local_listen_chat/loopback_connect_chat/generic_grant delta
// without sharing code with hitl.LocalPort.Covers.
func independentPortOracle(rawDelta string, port int, listen, connect bool) bool {
	var d struct {
		Kind         string   `json:"kind"`
		ListenPorts  []uint16 `json:"listen_ports"`
		ConnectPorts []uint16 `json:"connect_ports"`
		Grant        *struct {
			Predicate struct {
				LocalPort *struct {
					Port    int  `json:"port"`
					Listen  bool `json:"listen"`
					Connect bool `json:"connect"`
				} `json:"local_port"`
			} `json:"predicate"`
		} `json:"grant"`
	}
	if err := json.Unmarshal([]byte(rawDelta), &d); err != nil {
		return false
	}
	switch d.Kind {
	case "local_listen_chat":
		if connect || !listen {
			return false
		}
		if len(d.ListenPorts) == 0 {
			return true
		}
		for _, p := range d.ListenPorts {
			if int(p) == port {
				return true
			}
		}
		return false
	case "loopback_connect_chat":
		if listen || !connect {
			return false
		}
		if len(d.ConnectPorts) == 0 {
			return true
		}
		for _, p := range d.ConnectPorts {
			if int(p) == port {
				return true
			}
		}
		return false
	case "generic_grant":
		if d.Grant == nil || d.Grant.Predicate.LocalPort == nil {
			return false
		}
		lp := d.Grant.Predicate.LocalPort
		if (listen && !lp.Listen) || (connect && !lp.Connect) {
			return false
		}
		return lp.Port == 0 || lp.Port == port
	default:
		return false
	}
}

// TestAuthorityKindsI7IndependentOracle proves I7 across every rewritten row shape
// (generic_grant and all retired chat kinds) using independent oracles.
func TestAuthorityKindsI7IndependentOracle(t *testing.T) {
	allKinds := `'generic_grant','write_root_chat','read_path_chat','granted_path','local_listen_chat','loopback_connect_chat','socket_chat','direct_ip_chat','ask_quiet'`
	database := seedAuthorityKindsFixture(t, allKinds)
	root := pathgrant.Canonical(t.TempDir())
	child := filepath.Join(root, "sub", "file.txt")
	sibling := root + "-other"
	readFile := filepath.Join(root, "secret.pem")

	wrDelta := fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":"g_wr","scope":"chat","predicate":{"category":"write_root","pattern":%q}}}`, root, root)
	rpDelta := fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"g_rp","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, readFile, readFile)
	gpDelta := fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":"g_gp","scope":"chat","predicate":{"category":"path","pattern":%q}}}`, root, root)
	genPathDelta := fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"g_gen_path","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"path","pattern":%q,"path":{"path":%q,"access":"write","tree":true}}}}`, root, root)
	listenDelta := `{"kind":"local_listen_chat","chat_session_id":"chat-1","listen_ports":[8080],"grant":{"id":"g_listen","scope":"chat","predicate":{"category":"local_listen","pattern":"8080"}}}`
	connDelta := `{"kind":"loopback_connect_chat","chat_session_id":"chat-1","connect_ports":[9090],"grant":{"id":"g_conn","scope":"chat","predicate":{"category":"loopback_connect","pattern":"9090"}}}`
	sockDelta := `{"kind":"socket_chat","chat_session_id":"chat-1","action_digest":"act-sock","grant":{"id":"g_sock","scope":"chat","predicate":{"category":"socket_capability","pattern":"d1"}},"sockets":[{"approved_path":"/run/svc/app.sock","resolved_path":"/var/run/svc/app.sock","binding":{"enforcement":"retained_object","id":"inst-1"}}]}`
	dipDelta := `{"kind":"direct_ip_chat","chat_session_id":"chat-1","grant":{"id":"g_dip","scope":"chat","predicate":{"category":"direct_ip","pattern":"roots:direct"}},"direct_ip_lease":{"ActionDigest":"act-dip","RequestDigest":"req-dip","ConfinementDigest":"conf-dip","ChatConfinementDigest":"roots:direct","CommandSummary":"curl 203.0.113.10"}}`
	quietDelta := `{"kind":"ask_quiet","chat_session_id":"chat-1","ask_quiet":{"id":"q_1","key":"k","label":"l"}}`

	rows := []struct{ id, cp, delta string }{
		{"g_wr", "cp-wr", wrDelta},
		{"g_rp", "cp-rp", rpDelta},
		{"g_gp", "cp-gp", gpDelta},
		{"g_gen_path", "cp-gp2", genPathDelta},
		{"g_listen", "cp-l", listenDelta},
		{"g_conn", "cp-c", connDelta},
		{"g_sock", "cp-s", sockDelta},
		{"g_dip", "cp-d", dipDelta},
		{"q_1", "cp-q", quietDelta},
	}
	for _, r := range rows {
		_, err := database.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, ?, ?, '2026-10-01T00:00:00Z')`,
			r.id, r.cp, r.delta)
		testutil.FailErr(t, "seed "+r.id, err)
	}

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin authority-kinds tx", err)
	testutil.FailErr(t, "apply authority-kinds", migrations.AuthorityKinds().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit authority-kinds tx", tx.Commit())

	// Verify path rows against independentPathOracle.
	pathTargets := []string{root, child, readFile, sibling, filepath.Dir(root), "/"}
	for _, tc := range []struct{ id, raw string }{
		{"g_wr", wrDelta}, {"g_rp", rpDelta}, {"g_gp", gpDelta}, {"g_gen_path", genPathDelta},
	} {
		var gotJSON string
		testutil.FailErr(t, "read "+tc.id, database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = ?`, tc.id).Scan(&gotJSON))
		var got hitl.ApprovalAuthorityDelta
		testutil.FailErr(t, "decode "+tc.id, json.Unmarshal([]byte(gotJSON), &got))
		if got.Kind != hitl.AuthorityGrant || got.Grant == nil || got.Grant.Predicate.Path == nil {
			t.Fatalf("%s: unexpected migrated delta %s", tc.id, gotJSON)
		}
		for _, target := range pathTargets {
			for _, access := range []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite} {
				oldOK := independentPathOracle(tc.raw, target, access == pathgrant.AccessWrite)
				newOK := pathgrant.Covers(*got.Grant.Predicate.Path, target, access)
				if newOK != oldOK {
					t.Fatalf("I7 violation for %s target=%q access=%s: old=%v new=%v", tc.id, target, access, oldOK, newOK)
				}
			}
		}
	}

	// Verify port rows against independentPortOracle.
	for _, tc := range []struct{ id, raw string }{
		{"g_listen", listenDelta}, {"g_conn", connDelta},
	} {
		var gotJSON string
		testutil.FailErr(t, "read "+tc.id, database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = ?`, tc.id).Scan(&gotJSON))
		var got hitl.ApprovalAuthorityDelta
		testutil.FailErr(t, "decode "+tc.id, json.Unmarshal([]byte(gotJSON), &got))
		if got.Kind != hitl.AuthorityGrant || got.Grant == nil || got.Grant.Predicate.LocalPort == nil {
			t.Fatalf("%s: unexpected migrated delta %s", tc.id, gotJSON)
		}
		lp := got.Grant.Predicate.LocalPort
		for _, port := range []int{80, 8080, 9090, 9999} {
			for _, dir := range []struct{ l, c bool }{{true, false}, {false, true}, {true, true}} {
				oldOK := independentPortOracle(tc.raw, port, dir.l, dir.c)
				newOK := (!dir.l || lp.Listen) && (!dir.c || lp.Connect) && (lp.AnyPort || lp.Port == port)
				if newOK != oldOK {
					t.Fatalf("I7 violation for %s port=%d l=%v c=%v: old=%v new=%v", tc.id, port, dir.l, dir.c, oldOK, newOK)
				}
			}
		}
	}

	// Verify socket row against independentSocketOracle.
	var sockJSON string
	testutil.FailErr(t, "read g_sock", database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = 'g_sock'`).Scan(&sockJSON))
	var gotSock hitl.ApprovalAuthorityDelta
	testutil.FailErr(t, "decode g_sock", json.Unmarshal([]byte(sockJSON), &gotSock))
	if gotSock.Kind != hitl.AuthorityGrant || gotSock.Grant == nil || gotSock.Grant.Predicate.Socket == nil {
		t.Fatalf("g_sock: unexpected migrated delta %s", sockJSON)
	}
	for _, cand := range []confine.SocketGrant{
		{ApprovedPath: "/run/svc/app.sock", ResolvedPath: "/var/run/svc/app.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
		{ApprovedPath: "/run/svc/app.sock", ResolvedPath: "/var/run/svc/app.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-2"}},
		{ApprovedPath: "/run/svc/other.sock", ResolvedPath: "/var/run/svc/other.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
	} {
		if gotSock.Grant.Predicate.Socket.Matches(cand) != independentSocketOracle(sockDelta, cand) {
			t.Fatalf("I7 violation for g_sock candidate %+v", cand)
		}
	}

	// Verify direct_ip row against independentDirectIPOracle.
	var dipJSON string
	testutil.FailErr(t, "read g_dip", database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = 'g_dip'`).Scan(&dipJSON))
	var gotDIP hitl.ApprovalAuthorityDelta
	testutil.FailErr(t, "decode g_dip", json.Unmarshal([]byte(dipJSON), &gotDIP))
	if gotDIP.Kind != hitl.AuthorityGrant || gotDIP.Grant == nil || gotDIP.Grant.Predicate.DirectIP == nil {
		t.Fatalf("g_dip: unexpected migrated delta %s", dipJSON)
	}
	for _, cand := range []hitl.DirectIPLease{
		{ActionDigest: "act-dip", RequestDigest: "req-dip", ConfinementDigest: "conf-dip", ChatConfinementDigest: "roots:direct"},
		{ActionDigest: "act-other", RequestDigest: "req-other", ConfinementDigest: "conf-other", ChatConfinementDigest: "roots:other"},
	} {
		if gotDIP.Grant.Predicate.DirectIP.Matches(cand) != independentDirectIPOracle(dipDelta, cand) {
			t.Fatalf("I7 violation for g_dip candidate %+v", cand)
		}
	}

	// Verify ask_quiet survived intact.
	var qJSON string
	testutil.FailErr(t, "read q_1", database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = 'q_1'`).Scan(&qJSON))
	var gotQ hitl.ApprovalAuthorityDelta
	testutil.FailErr(t, "decode q_1", json.Unmarshal([]byte(qJSON), &gotQ))
	if gotQ.Kind != hitl.AuthorityAskQuiet || gotQ.AskQuiet == nil || gotQ.AskQuiet.ID != "q_1" {
		t.Fatalf("q_1: unexpected migrated delta %s", qJSON)
	}

	// Verify CHECK constraint refuses generic_grant and all 10 retired kinds afterwards.
	for _, refused := range []string{
		"generic_grant", "socket_permit", "socket_chat", "direct_ip_permit", "direct_ip_chat",
		"control_plane_permit", "write_root_chat", "read_path_chat", "local_listen_chat",
		"loopback_connect_chat", "granted_path", "current_action", "trust_destination",
	} {
		_, err := database.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-bad', ?, '2026-10-02T00:00:00Z')`,
			"bad_"+refused, fmt.Sprintf(`{"kind":%q}`, refused))
		if err == nil {
			t.Fatalf("CHECK constraint accepted disallowed kind %q", refused)
		}
	}
}

// TestAuthorityKindsRewritesStoredPlansAndNativeAuthority verifies checkpoints,
// approval_operations, and native_approval_authority_v1 bodies + digests.
func TestAuthorityKindsRewritesStoredPlansAndNativeAuthority(t *testing.T) {
	database := seedAuthorityKindsFixture(t, `'generic_grant','ask_quiet'`)

	payload := `{"approval_plan":{"id":"plan-1","options":[` +
		`{"id":"opt-gen","authority":[{"kind":"generic_grant","grant":{"id":"g-1","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"host","pattern":"example.com"}}}]},` +
		`{"id":"opt-sock","authority":[{"kind":"socket_permit","session_id":"s1","tool_call_id":"c1","action_digest":"a1","sockets":[{"approved_path":"/run/a.sock","resolved_path":"/run/a.sock"}]}]},` +
		`{"id":"opt-dip","authority":[{"kind":"direct_ip_permit","session_id":"s1","tool_call_id":"c2","action_digest":"a2","direct_ip_lease":{"ActionDigest":"a2","RequestDigest":"r2","ConfinementDigest":"cf2","CommandSummary":"curl 1.2.3.4"}}]},` +
		`{"id":"opt-cp","authority":[{"kind":"control_plane_permit","session_id":"s1","tool_call_id":"c3","execution_id":"e3","action_digest":"a3","control_plane_access":{"project_id":"p1","binding":{"path":"/etc/cp","access":"read"}}}]},` +
		`{"id":"opt-cur","authority":[{"kind":"current_action"}]},` +
		`{"id":"opt-trust","authority":[{"kind":"trust_destination","grant":{"id":"g-trust","scope":"device"},"trust_destination":{"provider_id":"p","destination_id":"d","label":"L"}}]}` +
		`]}}`
	nativeBody := `["native_approval_authority",1,["array",[["object",[[["utf8","authority"],["array",[["object",[[["utf8","action_digest"],["utf8",""]],[["utf8","ask_quiet"],["null"]],[["utf8","chat_session_id"],["utf8",""]],[["utf8","connect_ports"],["null"]],[["utf8","direct_ip_lease"],["null"]],[["utf8","execution_id"],["utf8",""]],[["utf8","grant"],["null"]],[["utf8","granted_path"],["null"]],[["utf8","kind"],["utf8","current_action"]],[["utf8","listen_ports"],["null"]],[["utf8","read_paths"],["null"]],[["utf8","session_id"],["utf8",""]],[["utf8","sockets"],["null"]],[["utf8","tool_call_id"],["utf8",""]],[["utf8","trust_destination"],["null"]],[["utf8","ttl_seconds"],["number","0"]],[["utf8","write_roots"],["null"]]]]]]],[["utf8","id"],["utf8","opt-cur"]]]]]]]`
	origSum := sha256.Sum256([]byte(nativeBody))
	origDigest := hex.EncodeToString(origSum[:])

	_, err := database.Exec(`INSERT INTO checkpoints (id, kind, payload_json, authority_format, authority_digest, authority_body) VALUES ('cp-1', 'tool_approval', ?, 'native_approval_authority_v1', ?, ?)`,
		payload, origDigest, nativeBody)
	testutil.FailErr(t, "seed checkpoint", err)

	opJSON := `{"id":"opt-gen","authority":[{"kind":"generic_grant","grant":{"id":"g-1","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"host","pattern":"example.com"}}}]}`
	_, err = database.Exec(`INSERT INTO approval_operations (checkpoint_id, session_id, option_id, option_json, status, authority_format, authority_digest, authority_body) VALUES ('cp-1', 'chat-1', 'opt-gen', ?, 'committed', 'native_approval_authority_v1', ?, ?)`,
		opJSON, origDigest, nativeBody)
	testutil.FailErr(t, "seed approval_operation", err)

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	testutil.FailErr(t, "apply authority-kinds", migrations.AuthorityKinds().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit tx", tx.Commit())

	var gotPayload, gotDigest, gotBody string
	testutil.FailErr(t, "read checkpoint", database.QueryRow(`SELECT payload_json, authority_digest, authority_body FROM checkpoints WHERE id = 'cp-1'`).Scan(&gotPayload, &gotDigest, &gotBody))
	for _, retired := range []string{"generic_grant", "socket_permit", "direct_ip_permit", "control_plane_permit"} {
		if strings.Contains(gotPayload, retired) {
			t.Fatalf("checkpoint payload still contains %q: %s", retired, gotPayload)
		}
	}
	newSum := sha256.Sum256([]byte(gotBody))
	if gotDigest != hex.EncodeToString(newSum[:]) || gotDigest == origDigest {
		t.Fatalf("checkpoint authority_digest = %s, want %x (changed from %s)", gotDigest, newSum, origDigest)
	}
	for _, retiredField := range []string{"action_digest", "sockets", "write_roots", "granted_path", "listen_ports"} {
		if strings.Contains(gotBody, retiredField) {
			t.Fatalf("native authority_body still contains retired field %q: %s", retiredField, gotBody)
		}
	}

	var gotOp, gotOpDigest, gotOpBody string
	testutil.FailErr(t, "read approval_operation", database.QueryRow(`SELECT option_json, authority_digest, authority_body FROM approval_operations WHERE checkpoint_id = 'cp-1'`).Scan(&gotOp, &gotOpDigest, &gotOpBody))
	if strings.Contains(gotOp, "generic_grant") || !strings.Contains(gotOp, `"kind":"grant"`) {
		t.Fatalf("approval_operation option_json not rewritten: %s", gotOp)
	}
	opSum := sha256.Sum256([]byte(gotOpBody))
	if gotOpDigest != hex.EncodeToString(opSum[:]) || gotOpDigest == origDigest {
		t.Fatalf("approval_operation authority_digest = %s, want %x (changed from %s)", gotOpDigest, opSum, origDigest)
	}
	for _, retiredField := range []string{"action_digest", "sockets", "write_roots", "granted_path", "listen_ports"} {
		if strings.Contains(gotOpBody, retiredField) {
			t.Fatalf("approval_operation native authority_body still contains retired field %q: %s", retiredField, gotOpBody)
		}
	}

	requireAuthorityVocabularyCoverage(t, map[hitl.AuthorityDeltaKind]bool{
		hitl.AuthorityCurrentAction:    true,
		hitl.AuthorityGrant:            true,
		hitl.AuthorityAskQuiet:         true,
		hitl.AuthorityTrustDestination: true,
	})
}

func TestAuthorityKindsRefusesUnknownKind(t *testing.T) {
	database := seedAuthorityKindsFixture(t, `'generic_grant','ask_quiet'`)
	_, err := database.Exec(`INSERT INTO checkpoints (id, kind, payload_json) VALUES ('cp-bad', 'tool_approval', '{"approval_plan":{"id":"p","options":[{"id":"o","authority":[{"kind":"future_unknown_kind"}]}]}}')`)
	testutil.FailErr(t, "seed unknown kind", err)

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	if err := migrations.AuthorityKinds().Apply(t.Context(), tx); err == nil {
		t.Fatal("expected unknown authority kind to be refused")
	}
	testutil.FailErr(t, "rollback refused tx", tx.Rollback())
}
