package migrations_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/db/migrations/grantrewrite"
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

// independentDBCanonical resolves a path spelling without calling pathgrant.
func independentDBCanonical(raw, home string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "~" {
		raw = home
	} else if strings.HasPrefix(raw, "~/") {
		raw = filepath.Join(home, raw[2:])
	}
	cleaned := filepath.Clean(raw)
	if !filepath.IsAbs(cleaned) {
		return ""
	}
	var tail []string
	cur := cleaned
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// independentDBOldCovers computes legacy coverage independently of pathgrant.Covers.
func independentDBOldCovers(grantSpelling string, grantWrite, grantTree bool, targetSpelling string, want pathgrant.Access, home string, foldsCase bool) bool {
	if want == pathgrant.AccessWrite && !grantWrite {
		return false
	}
	g := independentDBCanonical(grantSpelling, home)
	t := independentDBCanonical(targetSpelling, home)
	if g == "" || t == "" {
		return false
	}
	if foldsCase {
		g = strings.ToLower(g)
		t = strings.ToLower(t)
	}
	if t == g {
		return true
	}
	if !grantTree {
		return false
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(g, sep) {
		g += sep
	}
	return strings.HasPrefix(t, g)
}

func swapDBASCIIAlphaCase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c - 'A' + 'a')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type legacyDeltaSpec struct {
	name       string
	grantWrite bool
	grantTree  bool
	buildJSON  func(id, s string) string
}

func legacyDeltaSpecs() []legacyDeltaSpec {
	return []legacyDeltaSpec{
		{
			name:       "write_root_chat",
			grantWrite: true,
			grantTree:  true,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":"chat-1","write_roots":[%q],"grant":{"id":%q,"scope":"chat","predicate":{"category":"write_root","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "read_path_chat",
			grantWrite: false,
			grantTree:  false,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":%q,"scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "granted_path_read_exact",
			grantWrite: false,
			grantTree:  false,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":false},"grant":{"id":%q,"scope":"chat","predicate":{"category":"path","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "granted_path_read_tree",
			grantWrite: false,
			grantTree:  true,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":%q,"scope":"chat","predicate":{"category":"path","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "granted_path_write_exact",
			grantWrite: true,
			grantTree:  false,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":true,"tree":false},"grant":{"id":%q,"scope":"chat","predicate":{"category":"path","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "granted_path_write_tree",
			grantWrite: true,
			grantTree:  true,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"granted_path","chat_session_id":"chat-1","granted_path":{"path":%q,"write":true,"tree":true},"grant":{"id":%q,"scope":"chat","predicate":{"category":"path","pattern":%q}}}`, s, id, s)
			},
		},
		{
			name:       "generic_grant_legacy_write_root",
			grantWrite: true,
			grantTree:  true,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":%q,"scope":"chat","chat_session_id":"chat-1","predicate":{"category":"write_root","pattern":%q}}}`, id, s)
			},
		},
		{
			name:       "generic_grant_legacy_read_path",
			grantWrite: false,
			grantTree:  false,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":%q,"scope":"chat","chat_session_id":"chat-1","predicate":{"category":"read_path","pattern":%q}}}`, id, s)
			},
		},
		{
			name:       "generic_grant_legacy_granted_path_write_tree",
			grantWrite: true,
			grantTree:  true,
			buildJSON: func(id, s string) string {
				return fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":%q,"scope":"chat","chat_session_id":"chat-1","predicate":{"category":"path","pattern":%q},"granted_path":{"path":%q,"write":true,"tree":true}}}`, id, s, s)
			},
		},
	}
}

// TestI7DBRowRewritePreservesExactCoverage checks invariant I7 for chat_grants row rewrites:
// over generated old DB records (every legacy kind and category, and spellings with
// canonical, alias, trailing slash, .., ~, and case variant on case-folding volumes)
// and inside/outside/beside/missing targets for read and write, the rewritten
// generic_grant covers (target, access) iff the independent legacy oracle does.
func TestI7DBRowRewritePreservesExactCoverage(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	realDir := filepath.Join(fakeHome, "RealDir")
	childDir := filepath.Join(realDir, "Sub")
	besideDir := filepath.Join(fakeHome, "RealDir-Beside")
	outsideDir := filepath.Join(fakeHome, "Outside")
	dotdotPivot := filepath.Join(fakeHome, "Pivot")
	for _, d := range []string{childDir, besideDir, outsideDir, dotdotPivot} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	aliasDir := filepath.Join(fakeHome, "AliasDir")
	testutil.FailErr(t, "symlink alias", os.Symlink(realDir, aliasDir))

	realFile := filepath.Join(realDir, "File.txt")
	childFile := filepath.Join(childDir, "Deep.txt")
	besideFile := filepath.Join(besideDir, "File.txt")
	outsideFile := filepath.Join(outsideDir, "Other.txt")
	for _, f := range []string{realFile, childFile, besideFile, outsideFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("x"), 0o600))
	}

	foldsCase := confine.FoldsCase(realDir)

	type spellingCase struct {
		label string
		raw   string
	}
	genSpellings := func(p string) []spellingCase {
		isDir := false
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			isDir = true
		}
		relHome, err := filepath.Rel(fakeHome, p)
		testutil.FailErr(t, "rel home", err)
		out := []spellingCase{
			{label: "canonical", raw: p},
			{label: "dotdot", raw: dotdotPivot + string(filepath.Separator) + ".." + string(filepath.Separator) + relHome},
			{label: "tilde", raw: "~/" + filepath.ToSlash(relHome)},
		}
		if isDir {
			out = append(out, spellingCase{label: "trailing_slash", raw: p + string(filepath.Separator)})
		}
		if relReal := strings.TrimPrefix(p, realDir); relReal != p {
			alias := aliasDir + relReal
			out = append(out, spellingCase{label: "alias", raw: alias})
			if isDir {
				out = append(out, spellingCase{label: "alias_trailing_slash", raw: alias + string(filepath.Separator)})
			}
		}
		if foldsCase {
			dir, base := filepath.Split(p)
			out = append(out, spellingCase{label: "case_variant", raw: filepath.Join(dir, swapDBASCIIAlphaCase(base))})
		}
		return out
	}

	targets := []string{
		realDir, aliasDir, realFile, filepath.Join(aliasDir, "File.txt"),
		childDir, childFile, filepath.Join(aliasDir, "Sub", "Deep.txt"),
		filepath.Join(realDir, "MissingChild.txt"),
		filepath.Join(aliasDir, "MissingSub", "Leaf.txt"),
		besideDir, besideFile, outsideDir, outsideFile,
		filepath.Join(outsideDir, "Missing.txt"),
	}
	if foldsCase {
		targets = append(targets,
			filepath.Join(fakeHome, "realdir", "file.txt"),
			filepath.Join(fakeHome, "REALDIR", "SUB", "DEEP.TXT"),
		)
	}
	accesses := []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite}

	specs := legacyDeltaSpecs()

	grantAnchors := []string{realDir, realFile}
	for si, spec := range specs {
		for ai, anchor := range grantAnchors {
			for spi, sp := range genSpellings(anchor) {
				t.Run(spec.name+"/"+filepath.Base(anchor)+"/"+sp.label, func(t *testing.T) {
					db := openPathGrantMigrationFixtureDB(t)
					grantID := fmt.Sprintf("grant_%d_%d_%d", si, ai, spi)
					seedJSON := spec.buildJSON(grantID, sp.raw)
					if sp.label == "dotdot" && !strings.Contains(seedJSON, "..") {
						t.Fatalf("dotdot spelling lost parent segment before insert: %s", seedJSON)
					}
					_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES ('chat-1', ?, 'cp-1', ?, '2026-10-01T00:00:00Z')`,
						grantID, seedJSON)
					testutil.FailErr(t, "insert old chat_grant", err)

					tx, err := db.BeginTx(t.Context(), nil)
					testutil.FailErr(t, "begin tx", err)
					testutil.FailErr(t, "apply PathGrantRecord", migrations.PathGrantRecord().Apply(t.Context(), tx))
					testutil.FailErr(t, "commit tx", tx.Commit())

					var gotJSON string
					testutil.FailErr(t, "read rewritten row", db.QueryRow(`SELECT delta_json FROM chat_grants WHERE id = ?`, grantID).Scan(&gotJSON))
					var delta hitl.ApprovalAuthorityDelta
					testutil.FailErr(t, "unmarshal rewritten delta", json.Unmarshal([]byte(gotJSON), &delta))
					if string(delta.Kind) != "generic_grant" || delta.Grant == nil || delta.Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || delta.Grant.Predicate.Path == nil {
						t.Fatalf("unexpected rewritten delta: %s", gotJSON)
					}
					for _, target := range targets {
						for _, want := range accesses {
							oldOK := independentDBOldCovers(sp.raw, spec.grantWrite, spec.grantTree, target, want, fakeHome, foldsCase)
							newOK := pathgrant.Covers(*delta.Grant.Predicate.Path, target, want)
							if newOK != oldOK {
								t.Fatalf("I7 DB rewrite violated for %s spelling=%q target=%q access=%s: old=%v new=%v (path=%+v)",
									spec.name, sp.raw, target, want, oldOK, newOK, *delta.Grant.Predicate.Path)
							}
						}
					}
				})
			}
		}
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

	// Seed the legacy grant kinds and a duplicate write grant for cp-dup.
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

	// A legacy display copy can require normalization even when the lossless body does not.
	unchangedBody := `["native_approval_authority",1,["array",[["object",[[["utf8","id"],["utf8","opt-1"]]]]]]]`
	unchangedSum := sha256.Sum256([]byte(unchangedBody))
	unchangedDigest := hex.EncodeToString(unchangedSum[:])
	_, err = db.Exec(`INSERT INTO approval_operations (checkpoint_id, option_json, authority_format, authority_digest, authority_body) VALUES ('cp-display-only', ?, 'native_approval_authority_v1', ?, ?)`,
		opOption, unchangedDigest, unchangedBody)
	testutil.FailErr(t, "seed display-only approval operation", err)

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
	if strings.Contains(newOpBody, "write_root_chat") || !strings.Contains(newOpBody, `"access"`) {
		t.Fatalf("approval_operation authority_body not rewritten: %s", newOpBody)
	}
	wantOpSum := sha256.Sum256([]byte(newOpBody))
	if newOpDigest != hex.EncodeToString(wantOpSum[:]) || newOpDigest == oldDigest {
		t.Fatalf("approval_operation authority_digest mismatch: got %s, want %x (changed from %s)", newOpDigest, wantOpSum, oldDigest)
	}

	testutil.FailErr(t, "read display-only approval operation", db.QueryRow(`SELECT option_json, authority_digest, authority_body FROM approval_operations WHERE checkpoint_id = 'cp-display-only'`).Scan(&newOpOption, &newOpDigest, &newOpBody))
	if !strings.Contains(newOpOption, `"access":"read"`) || newOpDigest != unchangedDigest || newOpBody != unchangedBody {
		t.Fatal("display rewrite must preserve the unchanged native authority and digest")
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
		hitl.AuthorityCurrentAction:    true,
		hitl.AuthorityGrant:            true,
		hitl.AuthorityAskQuiet:         true,
		hitl.AuthorityTrustDestination: true,
	}
	requireAuthorityVocabularyCoverage(t, covered)
}

func TestPathGrantRecordDeduplicatesExpandedPathsAcrossSameCheckpoint(t *testing.T) {
	type grantRow struct {
		chat, cp, id, kind, path, access string
	}
	readRows := func(t *testing.T, db *sql.DB) []grantRow {
		t.Helper()
		rows, err := db.Query(`SELECT chat_session_id, checkpoint_id, id, delta_json FROM chat_grants ORDER BY chat_session_id, checkpoint_id, id`)
		testutil.FailErr(t, "query chat_grants", err)
		defer func() { _ = rows.Close() }()
		var out []grantRow
		for rows.Next() {
			var chat, cp, id, deltaJSON string
			testutil.FailErr(t, "scan chat_grant", rows.Scan(&chat, &cp, &id, &deltaJSON))
			var d struct {
				Kind  string `json:"kind"`
				Grant struct {
					Predicate struct {
						Path struct {
							Path   string `json:"path"`
							Access string `json:"access"`
						} `json:"path"`
					} `json:"predicate"`
				} `json:"grant"`
			}
			testutil.FailErr(t, "decode delta_json", json.Unmarshal([]byte(deltaJSON), &d))
			out = append(out, grantRow{
				chat: chat, cp: cp, id: id, kind: d.Kind,
				path: d.Grant.Predicate.Path.Path, access: d.Grant.Predicate.Path.Access,
			})
		}
		testutil.FailErr(t, "iter chat_grants", rows.Err())
		return out
	}

	for _, tc := range []struct {
		name            string
		multiID, soloID string
		soloGeneric     bool
		wantWinnerB     string
	}{
		{"multi_before_solo", "grant_1", "grant_2", false, grantrewrite.DerivedExtraGrantID("grant_1", 1)},
		{"solo_before_multi", "grant_2", "grant_1", false, "grant_1"},
		{"multi_with_generic_solo", "grant_1", "grant_2", true, "grant_2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openPathGrantMigrationFixtureDB(t)
			root := pathgrant.Canonical(t.TempDir())
			pathA := filepath.Join(root, "a.txt")
			pathB := filepath.Join(root, "b.txt")

			multiDelta := fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q,%q],"grant":{"id":%q,"scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, pathA, pathB, tc.multiID, pathA)
			var soloDelta string
			if tc.soloGeneric {
				soloDelta = fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":%q,"scope":"chat","chat_session_id":"chat-1","predicate":{"category":"path","pattern":%q,"path":{"path":%q,"access":"read","tree":false}}}}`, tc.soloID, pathB, pathB)
			} else {
				soloDelta = fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":%q,"scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, pathB, tc.soloID, pathB)
			}
			otherCPDelta := fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-1","read_paths":[%q],"grant":{"id":"grant_other_cp","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, pathB, pathB)
			otherChatDelta := fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":"chat-2","read_paths":[%q],"grant":{"id":"grant_other_chat","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, pathB, pathB)

			for _, seed := range []struct{ chat, id, cp, delta string }{
				{"chat-1", tc.multiID, "cp-same", multiDelta},
				{"chat-1", tc.soloID, "cp-same", soloDelta},
				{"chat-1", "grant_other_cp", "cp-other", otherCPDelta},
				{"chat-2", "grant_other_chat", "cp-same", otherChatDelta},
			} {
				_, err := db.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
					seed.chat, seed.id, seed.cp, seed.delta)
				testutil.FailErr(t, "seed "+seed.id, err)
			}

			tx, err := db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin", err)
			testutil.FailErr(t, "apply PathGrantRecord", migrations.PathGrantRecord().Apply(t.Context(), tx))
			testutil.FailErr(t, "commit", tx.Commit())

			got := readRows(t, db)
			want := []grantRow{
				{chat: "chat-1", cp: "cp-other", id: "grant_other_cp", kind: "generic_grant", path: pathB, access: "read"},
				{chat: "chat-1", cp: "cp-same", id: tc.multiID, kind: "generic_grant", path: pathA, access: "read"},
				{chat: "chat-1", cp: "cp-same", id: tc.wantWinnerB, kind: "generic_grant", path: pathB, access: "read"},
				{chat: "chat-2", cp: "cp-same", id: "grant_other_chat", kind: "generic_grant", path: pathB, access: "read"},
			}
			slices.SortFunc(want, func(a, b grantRow) int {
				if a.chat != b.chat {
					return strings.Compare(a.chat, b.chat)
				}
				if a.cp != b.cp {
					return strings.Compare(a.cp, b.cp)
				}
				return strings.Compare(a.id, b.id)
			})
			if !slices.Equal(got, want) {
				t.Fatalf("remaining rows =\n  %+v\nwant =\n  %+v", got, want)
			}
		})
	}
}
