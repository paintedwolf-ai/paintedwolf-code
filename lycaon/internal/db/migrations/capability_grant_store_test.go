package migrations_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func seedCapabilityGrantStoreFixture(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "capability-grant-store.db"))
	testutil.FailErr(t, "open fixture db", err)
	t.Cleanup(func() { _ = database.Close() })
	_, err = database.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE sessions (id TEXT PRIMARY KEY) STRICT;
INSERT INTO sessions VALUES ('chat-1'), ('chat-2');

CREATE TABLE chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN ('generic_grant', 'socket_chat', 'direct_ip_chat', 'ask_quiet')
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
`)
	testutil.FailErr(t, "create fixture schema", err)
	return database
}

// independentSocketOracle evaluates a legacy socket_chat delta against a
// candidate socket target without sharing code with hitl.SocketSubject.Matches.
func independentSocketOracle(rawDelta string, candidate confine.SocketGrant) bool {
	var delta struct {
		Kind    string `json:"kind"`
		Sockets []struct {
			ApprovedPath string `json:"approved_path"`
			ResolvedPath string `json:"resolved_path"`
			Binding      struct {
				Enforcement string `json:"enforcement"`
				ID          string `json:"id"`
			} `json:"binding"`
		} `json:"sockets"`
	}
	if err := json.Unmarshal([]byte(rawDelta), &delta); err != nil || delta.Kind != "socket_chat" {
		return false
	}
	for _, s := range delta.Sockets {
		if strings.TrimSpace(s.ApprovedPath) == strings.TrimSpace(candidate.ApprovedPath) &&
			strings.TrimSpace(s.ResolvedPath) == strings.TrimSpace(candidate.ResolvedPath) &&
			s.Binding.Enforcement == string(candidate.Binding.Enforcement) &&
			s.Binding.ID == candidate.Binding.ID {
			return true
		}
	}
	return false
}

// independentDirectIPOracle evaluates a legacy direct_ip_chat delta against a
// candidate direct-IP lease without sharing code with hitl.DirectIPSubject.Matches.
func independentDirectIPOracle(rawDelta string, candidate hitl.DirectIPLease) bool {
	var delta struct {
		Kind  string `json:"kind"`
		Lease struct {
			ActionDigest          string `json:"ActionDigest"`
			RequestDigest         string `json:"RequestDigest"`
			ConfinementDigest     string `json:"ConfinementDigest"`
			ChatConfinementDigest string `json:"ChatConfinementDigest"`
		} `json:"direct_ip_lease"`
	}
	if err := json.Unmarshal([]byte(rawDelta), &delta); err != nil || delta.Kind != "direct_ip_chat" {
		return false
	}
	if c := strings.TrimSpace(candidate.ChatConfinementDigest); c != "" && strings.TrimSpace(delta.Lease.ChatConfinementDigest) == c {
		return true
	}
	if candidate.ActionDigest != "" && candidate.RequestDigest != "" && candidate.ConfinementDigest != "" &&
		strings.TrimSpace(delta.Lease.ActionDigest) == strings.TrimSpace(candidate.ActionDigest) &&
		strings.TrimSpace(delta.Lease.RequestDigest) == strings.TrimSpace(candidate.RequestDigest) &&
		strings.TrimSpace(delta.Lease.ConfinementDigest) == strings.TrimSpace(candidate.ConfinementDigest) {
		return true
	}
	return false
}

// TestCapabilityGrantStoreI7IndependentOracle proves I7 for socket_chat and
// direct_ip_chat rows: rewriting never covers any target the old record did not
// cover, and preserves exact coverage for approved targets.
func TestCapabilityGrantStoreI7IndependentOracle(t *testing.T) {
	database := seedCapabilityGrantStoreFixture(t)

	socketDelta := `{"kind":"socket_chat","chat_session_id":"chat-1","action_digest":"act-sock","grant":{"id":"grant_sock","scope":"chat","predicate":{"category":"socket_capability","pattern":"digest-1"}},"sockets":[{"approved_path":"/run/svc/app.sock","resolved_path":"/var/run/svc/app.sock","binding":{"enforcement":"retained_object","id":"inst-1"}}]}`
	directIPDelta := `{"kind":"direct_ip_chat","chat_session_id":"chat-1","grant":{"id":"grant_dip","scope":"chat","predicate":{"category":"direct_ip","pattern":"roots-a:direct"}},"direct_ip_lease":{"ActionDigest":"act-dip","RequestDigest":"req-dip","ConfinementDigest":"conf-dip","ChatConfinementDigest":"roots-a:direct","DeclaredDestinations":["203.0.113.10:443"],"CommandSummary":"curl 203.0.113.10"}}`

	_, err := database.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES
		('chat-1', 'grant_sock', 'cp-sock', ?, '2026-10-01T00:00:00Z'),
		('chat-1', 'grant_dip', 'cp-dip', ?, '2026-10-01T00:00:00Z')`, socketDelta, directIPDelta)
	testutil.FailErr(t, "seed legacy socket and direct_ip chat_grants", err)

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin capability-grant-store tx", err)
	testutil.FailErr(t, "apply capability-grant-store", migrations.CapabilityGrantStore().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit capability-grant-store tx", tx.Commit())

	// Verify socket row against independent oracle.
	var migratedSockJSON string
	testutil.FailErr(t, "read migrated socket grant", database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = 'grant_sock'`).Scan(&migratedSockJSON))
	var migratedSock hitl.ApprovalAuthorityDelta
	testutil.FailErr(t, "decode migrated socket grant", json.Unmarshal([]byte(migratedSockJSON), &migratedSock))
	if string(migratedSock.Kind) != "generic_grant" || migratedSock.Grant == nil || migratedSock.Grant.Predicate.Socket == nil {
		t.Fatalf("unexpected migrated socket delta: %+v", migratedSock)
	}
	socketCandidates := []confine.SocketGrant{
		{ApprovedPath: "/run/svc/app.sock", ResolvedPath: "/var/run/svc/app.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
		{ApprovedPath: "/run/svc/app.sock", ResolvedPath: "/var/run/svc/app.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-2"}},
		{ApprovedPath: "/run/svc/app.sock", ResolvedPath: "/var/run/svc/app.sock", Binding: socketref.Binding{Enforcement: socketref.KernelPathname}},
		{ApprovedPath: "/run/svc/other.sock", ResolvedPath: "/var/run/svc/other.sock", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
		{ApprovedPath: "/run/svc", ResolvedPath: "/var/run/svc", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
		{ApprovedPath: "/run/svc/app.sock/child", ResolvedPath: "/var/run/svc/app.sock/child", Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "inst-1"}},
	}
	for _, cand := range socketCandidates {
		oldCovers := independentSocketOracle(socketDelta, cand)
		newCovers := migratedSock.Grant.Predicate.Socket.Matches(cand)
		if newCovers && !oldCovers {
			t.Fatalf("I7 violation: migrated socket grant covers %+v which old record did not", cand)
		}
		if oldCovers != newCovers {
			t.Fatalf("socket coverage drift for %+v: old=%v new=%v", cand, oldCovers, newCovers)
		}
	}

	// Verify direct_ip row against independent oracle.
	var migratedDIPJSON string
	testutil.FailErr(t, "read migrated direct_ip grant", database.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = 'grant_dip'`).Scan(&migratedDIPJSON))
	var migratedDIP hitl.ApprovalAuthorityDelta
	testutil.FailErr(t, "decode migrated direct_ip grant", json.Unmarshal([]byte(migratedDIPJSON), &migratedDIP))
	if string(migratedDIP.Kind) != "generic_grant" || migratedDIP.Grant == nil || migratedDIP.Grant.Predicate.DirectIP == nil {
		t.Fatalf("unexpected migrated direct_ip delta: %+v", migratedDIP)
	}
	dipCandidates := []hitl.DirectIPLease{
		{ActionDigest: "act-dip", RequestDigest: "req-dip", ConfinementDigest: "conf-dip", ChatConfinementDigest: "roots-a:direct"},
		{ActionDigest: "act-other", RequestDigest: "req-other", ConfinementDigest: "conf-other", ChatConfinementDigest: "roots-a:direct"},
		{ActionDigest: "act-dip", RequestDigest: "req-dip", ConfinementDigest: "conf-dip", ChatConfinementDigest: "roots-b:direct"},
		{ActionDigest: "act-other", RequestDigest: "req-dip", ConfinementDigest: "conf-dip", ChatConfinementDigest: "roots-b:direct"},
		{ActionDigest: "act-dip", RequestDigest: "req-other", ConfinementDigest: "conf-dip", ChatConfinementDigest: ""},
		{ActionDigest: "act-dip", RequestDigest: "req-dip", ConfinementDigest: "conf-other", ChatConfinementDigest: ""},
	}
	for _, cand := range dipCandidates {
		oldCovers := independentDirectIPOracle(directIPDelta, cand)
		newCovers := migratedDIP.Grant.Predicate.DirectIP.Matches(cand)
		if newCovers && !oldCovers {
			t.Fatalf("I7 violation: migrated direct_ip grant covers %+v which old record did not", cand)
		}
		if oldCovers != newCovers {
			t.Fatalf("direct_ip coverage drift for %+v: old=%v new=%v", cand, oldCovers, newCovers)
		}
	}

	// CHECK constraint must now reject retired socket_chat and direct_ip_chat kinds.
	for _, retired := range []string{"socket_chat", "direct_ip_chat"} {
		_, err := database.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-x', ?, '2026-10-02T00:00:00Z')`,
			"refused_"+retired, `{"kind":"`+retired+`"}`)
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q", retired)
		}
	}
}

// TestCapabilityGrantStoreRewritesStoredPermitsAndNativeAuthority verifies that
// permit kinds in checkpoints, approval_operations, and native_approval_authority_v1
// bodies are rewritten to scope=once grants with identical identity fields and
// recomputed authority_digest.
func TestCapabilityGrantStoreRewritesStoredPermitsAndNativeAuthority(t *testing.T) {
	database := seedCapabilityGrantStoreFixture(t)

	cpPayload := `{"approval_plan":{"options":[` +
		`{"id":"opt_sock","authority":[{"kind":"socket_permit","chat_session_id":"chat-1","session_id":"sess-1","tool_call_id":"call-1","execution_id":"exec-1","action_digest":"act-1","sockets":[{"approved_path":"/run/a.sock","resolved_path":"/run/a.sock","binding":{"enforcement":"kernel_pathname"}}]}]},` +
		`{"id":"opt_dip","authority":[{"kind":"direct_ip_permit","session_id":"sess-1","tool_call_id":"call-2","action_digest":"act-2","direct_ip_lease":{"ActionDigest":"act-2","RequestDigest":"req-2","ConfinementDigest":"conf-2"}}]},` +
		`{"id":"opt_cp","authority":[{"kind":"control_plane_permit","session_id":"sess-1","tool_call_id":"call-3","execution_id":"exec-3","action_digest":"act-3","control_plane_access":{"project_id":"proj-1","native_read":true,"binding":{"path":"/state/a","resolved_path":"/state/a","access":"read","subject":"state_tree","parent_identity":"p1","entry_identity":"e1"}}}]},` +
		`{"id":"opt_project","authority":[{"kind":"generic_grant","grant":{"id":"grant_project","scope":"project","predicate":{"category":"socket_path","pattern":"/run/link.sock"},"approved_path":"/run/link.sock","resolved_path":"/run/a.sock","socket_binding":{"enforcement":"kernel_pathname"}}}]}` +
		`]}}`
	nativeBody := `["native_approval_authority",1,["array",[["object",[[["utf8","authority"],["array",[["object",[[["utf8","action_digest"],["utf8","act-1"]],[["utf8","kind"],["utf8","socket_permit"]],[["utf8","session_id"],["utf8","sess-1"]],[["utf8","sockets"],["array",[["object",[[["utf8","approved_path"],["utf8","/run/a.sock"]],[["utf8","resolved_path"],["utf8","/run/a.sock"]]]]]]],[["utf8","tool_call_id"],["utf8","call-1"]]]]]]],[["utf8","id"],["utf8","opt_sock"]]]]]]]`
	origSum := sha256.Sum256([]byte(nativeBody))

	_, err := database.Exec(`INSERT INTO checkpoints (id, kind, payload_json, authority_format, authority_digest, authority_body) VALUES ('cp-1', 'tool_approval', ?, 'native_approval_authority_v1', ?, ?)`,
		cpPayload, hex.EncodeToString(origSum[:]), nativeBody)
	testutil.FailErr(t, "seed checkpoint", err)

	opJSON := `{"id":"opt_dip","authority":[{"kind":"direct_ip_permit","session_id":"sess-1","tool_call_id":"call-2","action_digest":"act-2","direct_ip_lease":{"ActionDigest":"act-2","RequestDigest":"req-2","ConfinementDigest":"conf-2"}}]}`
	_, err = database.Exec(`INSERT INTO approval_operations (checkpoint_id, session_id, option_id, option_json, status) VALUES ('cp-1', 'chat-1', 'opt_dip', ?, 'committed')`, opJSON)
	testutil.FailErr(t, "seed approval_operation", err)

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	testutil.FailErr(t, "apply capability-grant-store", migrations.CapabilityGrantStore().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit tx", tx.Commit())

	var gotPayload, gotDigest, gotBody string
	testutil.FailErr(t, "read checkpoint", database.QueryRow(`SELECT payload_json, authority_digest, authority_body FROM checkpoints WHERE id = 'cp-1'`).Scan(&gotPayload, &gotDigest, &gotBody))
	var parsed struct {
		Plan struct {
			Options []hitl.ApprovalOption `json:"options"`
		} `json:"approval_plan"`
	}
	testutil.FailErr(t, "decode migrated checkpoint", json.Unmarshal([]byte(gotPayload), &parsed))
	if len(parsed.Plan.Options) != 4 {
		t.Fatalf("options = %d, want 4", len(parsed.Plan.Options))
	}
	// A project socket grant that kept its socket beside the predicate names it in the predicate.
	projectG := parsed.Plan.Options[3].Authority[0].Grant
	wantTarget := hitl.ApprovalSocketTarget{ApprovedPath: "/run/link.sock", ResolvedPath: "/run/a.sock", Binding: socketref.Binding{Enforcement: socketref.KernelPathname}}
	if targets := projectG.SocketTargets(); len(targets) != 1 || targets[0] != wantTarget {
		t.Fatalf("migrated project socket grant names %+v, want %+v", targets, wantTarget)
	}
	// Check socket once grant
	sockG := parsed.Plan.Options[0].Authority[0].Grant
	if string(parsed.Plan.Options[0].Authority[0].Kind) != "generic_grant" || sockG == nil || sockG.Scope != hitl.ApprovalGrantScopeOnce ||
		sockG.Permit == nil || sockG.Permit.Identity.SessionID != "sess-1" || sockG.Permit.Identity.ToolCallID != "call-1" ||
		sockG.Permit.Identity.ExecutionID != "exec-1" || sockG.Permit.ActionDigest != "act-1" || sockG.Predicate.Socket == nil {
		t.Fatalf("migrated socket permit = %+v", parsed.Plan.Options[0].Authority[0])
	}
	// Check direct_ip once grant
	dipG := parsed.Plan.Options[1].Authority[0].Grant
	if string(parsed.Plan.Options[1].Authority[0].Kind) != "generic_grant" || dipG == nil || dipG.Scope != hitl.ApprovalGrantScopeOnce ||
		dipG.Permit == nil || dipG.Permit.ActionDigest != "act-2" || dipG.Permit.RequestDigest != "req-2" || dipG.Permit.ConfinementDigest != "conf-2" {
		t.Fatalf("migrated direct_ip permit = %+v", parsed.Plan.Options[1].Authority[0])
	}
	// Check control_plane once grant
	cpG := parsed.Plan.Options[2].Authority[0].Grant
	if string(parsed.Plan.Options[2].Authority[0].Kind) != "generic_grant" || cpG == nil || cpG.Scope != hitl.ApprovalGrantScopeOnce ||
		cpG.Permit == nil || cpG.Permit.Identity.ExecutionID != "exec-3" || cpG.Permit.ActionDigest != "act-3" || cpG.Predicate.ControlPlane == nil {
		t.Fatalf("migrated control_plane permit = %+v", parsed.Plan.Options[2].Authority[0])
	}
	// Native authority_body digest must match recomputed sha256.
	newSum := sha256.Sum256([]byte(gotBody))
	if gotDigest != hex.EncodeToString(newSum[:]) {
		t.Fatalf("authority_digest mismatch: got %s, want %x", gotDigest, newSum)
	}
	if strings.Contains(gotBody, "socket_permit") {
		t.Fatalf("native authority_body still contains socket_permit: %s", gotBody)
	}

	// Check approval_operations option_json
	var gotOp string
	testutil.FailErr(t, "read approval_operation", database.QueryRow(`SELECT option_json FROM approval_operations WHERE checkpoint_id = 'cp-1'`).Scan(&gotOp))
	var op hitl.ApprovalOption
	testutil.FailErr(t, "decode approval_operation", json.Unmarshal([]byte(gotOp), &op))
	if len(op.Authority) != 1 || string(op.Authority[0].Kind) != "generic_grant" || op.Authority[0].Grant == nil || op.Authority[0].Grant.Scope != hitl.ApprovalGrantScopeOnce {
		t.Fatalf("migrated approval_operation = %+v", op)
	}
}

func TestCapabilityGrantStoreCoversAuthorityVocabulary(t *testing.T) {
	requireAuthorityVocabularyCoverage(t, map[hitl.AuthorityDeltaKind]bool{
		hitl.AuthorityCurrentAction:    true,
		hitl.AuthorityGrant:            true,
		hitl.AuthorityAskQuiet:         true,
		hitl.AuthorityTrustDestination: true,
	})
}
