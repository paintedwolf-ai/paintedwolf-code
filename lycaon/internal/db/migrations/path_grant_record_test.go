package migrations_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func openPathGrantMigrationFixtureDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.db"))
	testutil.FailErr(t, "open sqlite fixture", err)
	t.Cleanup(func() { _ = database.Close() })
	_, err = database.Exec(`
PRAGMA foreign_keys = ON;
CREATE TABLE sessions (id TEXT PRIMARY KEY) STRICT;
INSERT INTO sessions VALUES ('chat-1'), ('chat-2');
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
    option_json TEXT NOT NULL,
    authority_format TEXT NOT NULL DEFAULT '',
    authority_digest TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE TABLE chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (json_valid(delta_json)),
    created_at TEXT NOT NULL,
    expires_at TEXT,
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN ('', 'native_approval_authority_v1')),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    PRIMARY KEY (chat_session_id, id)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_chat_grants_id ON chat_grants(id);
`)
	testutil.FailErr(t, "seed pre-migration tables", err)
	return database
}

// TestI7DBRowRewritePreservesExactCoverage checks invariant I7 for chat_grants row rewrites:
// for generated old DB deltas (write_root_chat, read_path_chat, granted_path, legacy generic_grant)
// and any path spelling, the rewritten generic_grant covers (target, access) iff the old delta did.
func TestI7DBRowRewritePreservesExactCoverage(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	childDir := filepath.Join(realDir, "sub")
	siblingDir := filepath.Join(base, "sibling")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(childDir, 0o755))
	testutil.FailErr(t, "mkdir sibling", os.MkdirAll(siblingDir, 0o755))
	aliasDir := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink alias", os.Symlink(realDir, aliasDir))

	realFile := filepath.Join(realDir, "file.txt")
	childFile := filepath.Join(childDir, "deep.txt")
	siblingFile := filepath.Join(siblingDir, "other.txt")
	for _, f := range []string{realFile, childFile, siblingFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("x"), 0o600))
	}

	targets := []string{
		realDir, aliasDir, realFile, filepath.Join(aliasDir, "file.txt"),
		childDir, childFile, filepath.Join(aliasDir, "sub", "deep.txt"),
		siblingDir, siblingFile, filepath.Join(realDir, "missing.txt"),
	}
	accesses := []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite}

	type deltaCase struct {
		name      string
		deltaJSON string
		oldCovers func(target string, want pathgrant.Access) bool
	}

	cases := []deltaCase{
		{
			name:      "write_root_chat_alias",
			deltaJSON: fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":"g1","scope":"chat","predicate":{"category":"write_root","pattern":%q}}}`, aliasDir+string(filepath.Separator), aliasDir),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: aliasDir, Access: pathgrant.AccessWrite, Tree: true}, target, want)
			},
		},
		{
			name:      "read_path_chat_alias",
			deltaJSON: fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"g2","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, filepath.Join(aliasDir, "file.txt"), filepath.Join(aliasDir, "file.txt")),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: realFile, Access: pathgrant.AccessRead, Tree: false}, target, want)
			},
		},
		{
			name:      "granted_path_read_tree",
			deltaJSON: fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":"g3","scope":"chat","predicate":{"category":"path","pattern":%q}}}`, aliasDir, aliasDir),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: realDir, Access: pathgrant.AccessRead, Tree: true}, target, want)
			},
		},
		{
			name:      "granted_path_write_exact",
			deltaJSON: fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":true,"tree":false},"grant":{"id":"g4","scope":"chat","predicate":{"category":"path","pattern":%q}}}`, filepath.Join(aliasDir, "file.txt"), filepath.Join(aliasDir, "file.txt")),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: realFile, Access: pathgrant.AccessWrite, Tree: false}, target, want)
			},
		},
		{
			name:      "generic_grant_legacy_write_root",
			deltaJSON: fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"g5","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"write_root","pattern":%q}}}`, aliasDir),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: realDir, Access: pathgrant.AccessWrite, Tree: true}, target, want)
			},
		},
		{
			name:      "generic_grant_legacy_granted_path",
			deltaJSON: fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"g6","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"path","pattern":%q},"granted_path":{"path":%q,"write":true,"tree":true}}}`, aliasDir, aliasDir),
			oldCovers: func(target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: realDir, Access: pathgrant.AccessWrite, Tree: true}, target, want)
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openPathGrantMigrationFixtureDB(t)
			grantID := fmt.Sprintf("grant_%d", i)
			_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-1', ?, '2026-10-01T00:00:00Z')`, grantID, tc.deltaJSON)
			testutil.FailErr(t, "insert old chat_grant", err)

			tx, err := db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin tx", err)
			testutil.FailErr(t, "apply PathGrantRecord", migrations.PathGrantRecord().Apply(t.Context(), tx))
			testutil.FailErr(t, "commit tx", tx.Commit())

			var gotJSON string
			testutil.FailErr(t, "read rewritten row", db.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = ?`, grantID).Scan(&gotJSON))
			var delta hitl.ApprovalAuthorityDelta
			testutil.FailErr(t, "unmarshal rewritten delta", json.Unmarshal([]byte(gotJSON), &delta))
			if delta.Kind != hitl.AuthorityGenericGrant || delta.Grant == nil || delta.Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || delta.Grant.Predicate.Path == nil {
				t.Fatalf("unexpected rewritten delta: %s", gotJSON)
			}
			for _, target := range targets {
				for _, want := range accesses {
					oldOK := tc.oldCovers(target, want)
					newOK := pathgrant.Covers(*delta.Grant.Predicate.Path, target, want)
					if newOK != oldOK {
						t.Fatalf("I7 DB rewrite violated for %s target=%q access=%s: old=%v new=%v (path=%+v)",
							tc.name, target, want, oldOK, newOK, *delta.Grant.Predicate.Path)
					}
				}
			}
		})
	}
}

// TestPathGrantRecordMigrationDeduplicatesRewritesNativeBodyAndEnforcesCheck verifies
// that PathGrantRecord rewrites all legacy kinds, removes duplicate same-checkpoint
// generic_grant rows, rewrites native authority_body and recomputes authority_digest,
// enforces the CHECK constraint on retired kinds, and covers every declared authority kind.
func TestPathGrantRecordMigrationDeduplicatesRewritesNativeBodyAndEnforcesCheck(t *testing.T) {
	db := openPathGrantMigrationFixtureDB(t)
	root := pathgrant.Canonical(t.TempDir())
	readFile := filepath.Join(root, "secret.pem")

	// Build a native_approval_authority_v1 body containing a write_root_chat + duplicate generic_grant.
	nativeBody := fmt.Sprintf(`["native_approval_authority",1,["array",[["object",[[["utf8","authority"],["array",[["object",[[["utf8","chat_session_id"],["utf8","chat-1"]],[["utf8","grant"],["object",[[["utf8","chat_session_id"],["utf8","chat-1"]],[["utf8","id"],["utf8","grant_wr_chat"]],[["utf8","predicate"],["object",[[["utf8","category"],["utf8","write_root"]],[["utf8","pattern"],["utf8",%q]]]]],[["utf8","scope"],["utf8","chat"]]]]],[["utf8","kind"],["utf8","write_root_chat"]],[["utf8","write_roots"],["array",[["utf8",%q]]]]]],["object",[[["utf8","grant"],["object",[[["utf8","chat_session_id"],["utf8","chat-1"]],[["utf8","id"],["utf8","grant_wr_gen"]],[["utf8","predicate"],["object",[[["utf8","category"],["utf8","write_root"]],[["utf8","pattern"],["utf8",%q]]]]],[["utf8","scope"],["utf8","project"]]]]],[["utf8","kind"],["utf8","generic_grant"]]]]]]],[["utf8","id"],["utf8","opt-1"]]]]]]]`, root, root, root)
	oldDigestSum := sha256.Sum256([]byte(nativeBody))
	oldDigest := hex.EncodeToString(oldDigestSum[:])

	// Seed chat_grants with duplicate write_root_chat + generic_grant for cp-dup, plus read_path_chat, granted_path, and remaining kinds.
	seeds := []struct {
		id, cp, delta, format, digest, body string
	}{
		{"grant_wr_dup_1", "cp-dup", fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":"grant_wr_dup_1","scope":"chat","predicate":{"category":"write_root","pattern":%q}}}`, root, root), "native_approval_authority_v1", oldDigest, nativeBody},
		{"grant_wr_dup_2", "cp-dup", fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"grant_wr_dup_2","scope":"chat","chat_session_id":"chat-1","predicate":{"category":"write_root","pattern":%q}}}`, root), "", "", ""},
		{"grant_rp", "cp-rp", fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"grant_rp","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, readFile, readFile), "", "", ""},
		{"grant_gp", "cp-gp", fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":"grant_gp","scope":"chat","predicate":{"category":"path","pattern":%q}}}`, root, root), "", "", ""},
		{"grant_sock", "cp-sock", `{"kind":"socket_chat","chat_session_id":"chat-1","grant":{"id":"grant_sock","scope":"chat","predicate":{"category":"socket_path","pattern":"/tmp/a.sock"}}}`, "", "", ""},
		{"grant_ip", "cp-ip", `{"kind":"direct_ip_chat","chat_session_id":"chat-1","grant":{"id":"grant_ip","scope":"chat","predicate":{"category":"direct_ip","pattern":"1.2.3.4"}}}`, "", "", ""},
		{"grant_listen", "cp-listen", `{"kind":"local_listen_chat","chat_session_id":"chat-1","grant":{"id":"grant_listen","scope":"chat","predicate":{"category":"local_listen","pattern":"8080"}}}`, "", "", ""},
		{"grant_loop", "cp-loop", `{"kind":"loopback_connect_chat","chat_session_id":"chat-1","grant":{"id":"grant_loop","scope":"chat","predicate":{"category":"loopback_connect","pattern":"8080"}}}`, "", "", ""},
		{"quiet_1", "cp-quiet", `{"kind":"ask_quiet","chat_session_id":"chat-1","ask_quiet":{"id":"quiet_1","key":"k","label":"l"}}`, "", "", ""},
	}
	for _, s := range seeds {
		_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at, authority_format, authority_digest, authority_body) VALUES ('chat-1', ?, ?, ?, '2026-10-01T00:00:00Z', ?, ?, ?)`,
			s.id, s.cp, s.delta, s.format, s.digest, s.body)
		testutil.FailErr(t, "seed chat_grant "+s.id, err)
	}

	// Seed checkpoints and approval_operations with payload_json, option_json, and native authority_body.
	cpPayload := fmt.Sprintf(`{"approval_plan":{"id":"plan-1","options":[{"id":"opt-1","authority":[{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":"grant_wr_chat","scope":"chat","predicate":{"category":"write_root","pattern":%q}}},{"kind":"generic_grant","grant":{"id":"grant_wr_gen","scope":"project","predicate":{"category":"write_root","pattern":%q}}}]}]}}`, root, root, root)
	_, err := db.Exec(`INSERT INTO checkpoints (id, kind, payload_json, authority_format, authority_digest, authority_body) VALUES ('cp-dup', 'tool_approval', ?, 'native_approval_authority_v1', ?, ?)`,
		cpPayload, oldDigest, nativeBody)
	testutil.FailErr(t, "seed checkpoint", err)

	opOption := fmt.Sprintf(`{"id":"opt-1","authority":[{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"grant_rp","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}]}`, readFile, readFile)
	_, err = db.Exec(`INSERT INTO approval_operations (checkpoint_id, option_json, authority_format, authority_digest, authority_body) VALUES ('cp-dup', ?, 'native_approval_authority_v1', ?, ?)`,
		opOption, oldDigest, nativeBody)
	testutil.FailErr(t, "seed approval_operation", err)

	tx, err := db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration tx", err)
	testutil.FailErr(t, "apply PathGrantRecord", migrations.PathGrantRecord().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit migration tx", tx.Commit())

	// Verify deduplication: cp-dup should have 1 row (down from 2).
	var dupCount int
	testutil.FailErr(t, "count cp-dup chat_grants", db.QueryRow(`SELECT COUNT(*) FROM chat_grants WHERE checkpoint_id = 'cp-dup'`).Scan(&dupCount))
	if dupCount != 1 {
		t.Fatalf("cp-dup chat_grants = %d, want 1 (duplicate removed)", dupCount)
	}

	// Verify checkpoints payload_json + authority_body + authority_digest.
	var newPayload, newCPDigest, newCPBody string
	testutil.FailErr(t, "read checkpoint", db.QueryRow(`SELECT payload_json, authority_digest, authority_body FROM checkpoints WHERE id = 'cp-dup'`).Scan(&newPayload, &newCPDigest, &newCPBody))
	if strings.Contains(newPayload, "write_root_chat") || !strings.Contains(newPayload, `"access":"write"`) {
		t.Fatalf("checkpoint payload_json not rewritten: %s", newPayload)
	}
	if strings.Contains(newCPBody, "write_root_chat") || !strings.Contains(newCPBody, `"access"`) {
		t.Fatalf("checkpoint authority_body not rewritten: %s", newCPBody)
	}
	wantSum := sha256.Sum256([]byte(newCPBody))
	if newCPDigest != hex.EncodeToString(wantSum[:]) || newCPDigest == oldDigest {
		t.Fatalf("checkpoint authority_digest mismatch: got %s, want %x", newCPDigest, wantSum)
	}

	// Verify approval_operations option_json + authority_body + authority_digest.
	var newOpOption, newOpDigest, newOpBody string
	testutil.FailErr(t, "read approval_operation", db.QueryRow(`SELECT option_json, authority_digest, authority_body FROM approval_operations WHERE checkpoint_id = 'cp-dup'`).Scan(&newOpOption, &newOpDigest, &newOpBody))
	if strings.Contains(newOpOption, "read_path_chat") || !strings.Contains(newOpOption, `"access":"read"`) {
		t.Fatalf("approval_operation option_json not rewritten: %s", newOpOption)
	}
	wantOpSum := sha256.Sum256([]byte(newOpBody))
	if newOpDigest != hex.EncodeToString(wantOpSum[:]) {
		t.Fatalf("approval_operation authority_digest mismatch: got %s, want %x", newOpDigest, wantOpSum)
	}

	// Verify CHECK constraint refuses every retired kind afterwards.
	for _, retired := range []string{"write_root_chat", "read_path_chat", "granted_path"} {
		_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-new', ?, '2026-10-02T00:00:00Z')`,
			"bad_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q", retired)
		}
	}

	// Verify requireAuthorityVocabularyCoverage covers every declared AuthorityDeltaKind.
	covered := map[hitl.AuthorityDeltaKind]bool{
		hitl.AuthorityCurrentAction:       true,
		hitl.AuthorityGenericGrant:        true,
		hitl.AuthoritySocketPermit:        true,
		hitl.AuthoritySocketChat:          true,
		hitl.AuthorityDirectIPPermit:      true,
		hitl.AuthorityDirectIPChat:        true,
		hitl.AuthorityWriteRootChat:       true,
		hitl.AuthorityReadPathChat:        true,
		hitl.AuthorityLocalListenChat:     true,
		hitl.AuthorityLoopbackConnectChat: true,
		hitl.AuthorityGrantedPath:         true,
		hitl.AuthorityAskQuiet:            true,
		hitl.AuthorityTrustDestination:    true,
	}
	requireAuthorityVocabularyCoverage(t, covered)
}
