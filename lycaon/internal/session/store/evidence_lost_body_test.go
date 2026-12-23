package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// lostBodyFixture stores one read record and returns its body file path.
func lostBodyFixture(t *testing.T) (store *Repositories, sessionID, bodyPath string) {
	t.Helper()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	store = NewSQL(sqlDB)
	store.SetDataDir(dir)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	testutil.FailErr(t, "UpsertEvidenceRecord", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "read#1", Kind: "read", Shape: "file_region", Fidelity: "structured", SourceTool: "read",
		Path: "src/foo.go", LineRanges: []evidence.LineRange{{Start: 42, End: 42}}, Body: []string{"42| token check"},
	}))
	var sha string
	testutil.FailErr(t, "read body digest", sqlDB.QueryRowContext(ctx,
		`SELECT content_blob_sha256 FROM evidence_records WHERE session_id = ? AND handle = 'read#1'`, sess.ID).Scan(&sha))
	rel, err := contentblob.RelPath(sha)
	testutil.FailErr(t, "body path", err)
	return store, sess.ID, filepath.Join(contentblob.StoreFor(dir, testdbseed.DefaultProjectID).Root, filepath.FromSlash(rel))
}

// A missing body file leaves the record loadable without its body.
func TestLoadLedgerKeepsARecordWhoseBodyFileIsMissing(t *testing.T) {
	store, sessionID, bodyPath := lostBodyFixture(t)
	testutil.FailErr(t, "remove body file", os.Remove(bodyPath))

	ev, err := store.Evidence.LoadLedger(context.Background(), sessionID)
	testutil.FailErr(t, "LoadLedger with a lost body", err)
	got, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok {
		t.Fatal("the record vanished with its body")
	}
	if got.Path != "src/foo.go" || len(got.LineRanges) != 1 || got.LineRanges[0].Start != 42 {
		t.Fatalf("record metadata was not kept: %+v", got)
	}
	if len(got.Body) != 0 {
		t.Fatalf("a lost body loaded as %q", got.Body)
	}
	if evidence.ExcerptMatchesHandle(ev, "read#1", "src/foo.go", 42, "token check") {
		t.Fatal("an excerpt matched a body that no longer exists")
	}
}

func TestLoadLedgerReportsALostBodyOnce(t *testing.T) {
	store, sessionID, bodyPath := lostBodyFixture(t)
	testutil.FailErr(t, "remove body file", os.Remove(bodyPath))

	for range 3 {
		_, err := store.Evidence.LoadLedger(context.Background(), sessionID)
		testutil.FailErr(t, "LoadLedger", err)
	}
	if got := store.core.lostBodies.Len(); got != 1 {
		t.Fatalf("lost bodies remembered = %d, want the one digest", got)
	}
}

// A damaged body loads with BodyUnavailable=true so the session stays recoverable,
// other records remain usable, the damaged blob is untouched, and the damaged
// record can never ground any citation.
func TestLoadLedgerMarksDamagedBodyUnavailableAndRecovers(t *testing.T) {
	store, sessionID, bodyPath := lostBodyFixture(t)
	damagedBytes := []byte("not zstd")
	testutil.FailErr(t, "damage body file", os.WriteFile(bodyPath, damagedBytes, 0o600))

	// Add a second healthy observation on the same session to confirm recovery.
	ctx := context.Background()
	testutil.FailErr(t, "UpsertEvidenceRecord healthy", store.Evidence.UpsertEvidenceRecord(ctx, sessionID, evidence.Record{
		Handle: "read#2", Kind: "read", Shape: "file_region", Fidelity: "structured", SourceTool: "read",
		Path: "src/bar.go", LineRanges: []evidence.LineRange{{Start: 1, End: 2}}, Body: []string{"1| package bar", "2| const OK = true"},
	}))

	ev, err := store.Evidence.LoadLedger(ctx, sessionID)
	testutil.FailErr(t, "LoadLedger with a damaged body", err)

	got, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok {
		t.Fatal("damaged record vanished from Handles (would violate non-empty ledger / monotonic ordinals)")
	}
	if !ev.BodyUnavailable("read#1") || len(got.Body) != 0 {
		t.Fatalf("damaged record = %+v, want ev.BodyUnavailable(read#1)=true and empty Body", got)
	}
	if handles := ev.UnavailableBodyHandles(); len(handles) != 1 || handles[0] != "read#1" {
		t.Fatalf("UnavailableBodyHandles = %v, want [read#1]", handles)
	}

	// Damaged record must never ground via handle, path, coordinate, or excerpt.
	if res := evidence.ResolveObservation(evidence.CitationRoots{}, ev, "read#1", evidence.Triple{Path: "src/foo.go", Line: 42}); res.Verdict != evidence.VerdictUnverifiable || res.Reason != evidence.VerifyReasonBodyUnavailable {
		t.Fatalf("ResolveObservation(damaged) = %+v, want unverifiable/%s", res, evidence.VerifyReasonBodyUnavailable)
	}
	if res := evidence.Resolve(evidence.CitationRoots{}, evidence.Triple{Path: "src/foo.go", Line: 42}, ev, ""); res.Verdict != evidence.VerdictUnverifiable {
		t.Fatalf("Resolve(damaged path) = %+v, want unverifiable", res)
	}
	if evidence.ExcerptMatchesHandle(ev, "read#1", "src/foo.go", 42, "token check") {
		t.Fatal("damaged record matched excerpt")
	}

	// Healthy record in the same ledger remains fully usable.
	if res := evidence.Resolve(evidence.CitationRoots{}, evidence.Triple{Path: "src/bar.go", Line: 2, Excerpt: "const OK = true"}, ev, ""); res.Verdict != evidence.VerdictMatched || res.Handle != "read#2" {
		t.Fatalf("Resolve(healthy) = %+v, want matched/read#2", res)
	}

	// Damaged blob must never be deleted or rewritten.
	raw, err := os.ReadFile(bodyPath)
	testutil.FailErr(t, "read damaged blob after load", err)
	if string(raw) != string(damagedBytes) {
		t.Fatalf("damaged blob mutated: got %q want %q", raw, damagedBytes)
	}
}

func TestLedgerReadErrorDoesNotConsumeDamageDiagnostic(t *testing.T) {
	store, sessionID, path := lostBodyFixture(t)
	ctx := context.Background()
	testutil.FailErr(t, "hold body", os.Rename(path, path+".held"))
	testutil.FailErr(t, "deny read as a file", os.Mkdir(path, 0700))
	ledger, err := store.Evidence.LoadLedger(ctx, sessionID)
	testutil.FailErr(t, "load unavailable", err)
	if !ledger.BodyUnavailable("read#1") || store.core.lostBodies.Len() != 0 {
		t.Fatal("read failure did not preserve temporary unavailability")
	}
	testutil.FailErr(t, "restore path", os.Remove(path))
	testutil.FailErr(t, "restore body", os.Rename(path+".held", path))
	ledger, err = store.Evidence.LoadLedger(ctx, sessionID)
	testutil.FailErr(t, "reload", err)
	if ledger.BodyUnavailable("read#1") || !evidence.ExcerptMatchesHandle(ledger, "read#1", "src/foo.go", 42, "token check") {
		t.Fatal("restored evidence was unavailable")
	}
	testutil.FailErr(t, "damage body", os.WriteFile(path, []byte("bad zstd"), 0600))
	ledger, err = store.Evidence.LoadLedger(ctx, sessionID)
	testutil.FailErr(t, "load damaged", err)
	if !ledger.BodyUnavailable("read#1") || store.core.lostBodies.Len() != 1 {
		t.Fatal("damage diagnostic lost")
	}
}

// A handle stands for the full text only while its record is complete, its
// stored body is readable, and its bytes are the ones the caller holds.
func TestEvidenceHandleResolvesOnlyItsCompleteStoredText(t *testing.T) {
	store, sessionID, bodyPath := lostBodyFixture(t)
	ctx := t.Context()
	const detail = "first finding\nsecond finding"
	digest := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	whole, err := store.Evidence.CommitAdvisoryDetail(ctx, sessionID, "", "command", detail, false)
	testutil.FailErr(t, "commit whole detail", err)
	cut, err := store.Evidence.CommitAdvisoryDetail(ctx, sessionID, "", "command", detail, true)
	testutil.FailErr(t, "commit cut detail", err)
	ledger, err := store.Evidence.LoadLedger(ctx, sessionID)
	testutil.FailErr(t, "LoadLedger", err)
	if rec, ok := evidence.ResolveHandle(ledger, whole); !ok || rec.Path != "" || strings.Join(rec.Body, "\n") != detail {
		t.Fatalf("stored detail = %+v, found=%t", rec, ok)
	}
	size := int64(len(detail))
	for name, tc := range map[string]struct {
		session, handle, digest string
		bytes                   int64
		full                    bool
	}{
		"complete":        {sessionID, whole, digest(detail), size, true},
		"truncated":       {sessionID, cut, digest(detail), size, false},
		"other text":      {sessionID, whole, digest("other"), size, false},
		"other length":    {sessionID, whole, digest(detail), size + 1, false},
		"other session":   {"other-session", whole, digest(detail), size, false},
		"unknown handle":  {sessionID, "advisory#99", digest(detail), size, false},
		"no digest given": {sessionID, whole, "", size, false},
	} {
		if got := store.Evidence.ResolveEvidenceHandleFull(ctx, tc.session, tc.handle, tc.digest, tc.bytes); got != tc.full {
			t.Errorf("%s: full=%t, want %t", name, got, tc.full)
		}
	}
	const read = "42| token check"
	if !store.Evidence.ResolveEvidenceHandleFull(ctx, sessionID, "read#1", digest(read), int64(len(read))) {
		t.Error("a complete read does not stand for its text")
	}
	testutil.FailErr(t, "remove body file", os.Remove(bodyPath))
	if store.Evidence.ResolveEvidenceHandleFull(ctx, sessionID, "read#1", digest(read), int64(len(read))) {
		t.Error("a handle whose stored body is gone still stands for its text")
	}
}

func TestAdvisoryDetailNeedsASessionAndALiveRequest(t *testing.T) {
	store, sessionID, _ := lostBodyFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := store.Evidence.CommitAdvisoryDetail(ctx, " ", "", "command", "detail", false); err == nil {
		t.Error("detail was stored without a session")
	}
	if _, err := store.Evidence.CommitAdvisoryDetail(ctx, "missing-session", "", "command", "detail", false); err == nil {
		t.Error("detail was stored for a session that does not exist")
	}
	cancel()
	if _, err := store.Evidence.CommitAdvisoryDetail(ctx, sessionID, "", "command", "detail", false); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled commit = %v", err)
	}
	ledger, err := store.Evidence.LoadLedger(t.Context(), sessionID)
	testutil.FailErr(t, "LoadLedger", err)
	if _, ok := evidence.ResolveHandle(ledger, "advisory#1"); ok {
		t.Error("a refused commit left a record")
	}
}
