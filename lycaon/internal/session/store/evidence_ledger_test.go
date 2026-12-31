package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvidenceRecordPayloadHasOneVersionedShape(t *testing.T) {
	raw, err := evidenceLineRanges(evidence.Record{LineRanges: []evidence.LineRange{{Start: 2, End: 3}}}).encode()
	testutil.FailErr(t, "encode line ranges", err)
	var payload map[string]any
	testutil.FailErr(t, "decode payload", json.Unmarshal([]byte(raw), &payload))
	if payload["v"] != float64(1) {
		t.Fatalf("payload = %s, want v=1 object", raw)
	}
	var rec evidence.Record
	if err := unmarshalEvidenceLineRanges(`[{"start":2,"end":3}]`, &rec); err == nil {
		t.Fatal("array payload must be rejected")
	}
}

func TestEvidenceLedgerStore_roundTrip(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	body := []string{"line 42: token check"}
	ranges := []evidence.LineRange{{Start: 42, End: 42}}
	rec := evidence.Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      "file_region",
		Fidelity:   "structured",
		SourceTool: "read",
		Path:       "src/foo.go",
		LineRanges: ranges,
		Body:       body,
	}
	testutil.FailErr(t, "UpsertEvidenceRecord", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, rec))

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	got, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok {
		t.Fatal("missing read#1")
	}
	if got.Path != rec.Path || len(got.Body) != 1 || got.Body[0] != body[0] {
		t.Fatalf("record = %+v want path/body round-trip", got)
	}
	if len(got.LineRanges) != 1 || got.LineRanges[0].Start != 42 {
		t.Fatalf("line_ranges = %+v", got.LineRanges)
	}
}

func TestEvidenceLedgerStore_upsertIdempotent(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	rec := evidence.Record{Handle: "read#1", Kind: "read", Path: "a.go", Body: []string{"x"}}
	testutil.FailErr(t, "UpsertEvidenceRecord first", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, rec))
	testutil.FailErr(t, "UpsertEvidenceRecord retry", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, rec))

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	if len(ev.Handles) != 1 {
		t.Fatalf("handles = %d want 1", len(ev.Handles))
	}
}

func TestEvidenceLedgerStore_markSuperseded(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	old := evidence.Record{Handle: "read#1", Kind: "read", Path: "src/a.go", Body: []string{"old"}}
	newRec := evidence.Record{Handle: "read#2", Kind: "read", Path: "src/a.go", Body: []string{"new"}}
	testutil.FailErr(t, "UpsertEvidenceRecord old", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, old))
	testutil.FailErr(t, "UpsertEvidenceRecord new", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, newRec))
	testutil.FailErr(t, "MarkSuperseded", markSuperseded(ctx, store.core.queries, sess.ID, "read#1", "read#2"))

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	if rec, ok := evidence.ResolveHandle(ev, "read#1"); !ok || rec.SupersededBy != "read#2" || rec.Body[0] != "old" {
		t.Fatalf("historical observation lost: %+v", rec)
	}
	if got := ev.ByPath["src/a.go"]; len(got) != 1 || got[0] != "read#2" {
		t.Fatalf("current path binding = %v", got)
	}
	got, ok := evidence.ResolveHandle(ev, "read#2")
	if !ok || got.Body[0] != "new" {
		t.Fatalf("live record = %+v ok=%v", got, ok)
	}
}

func TestStoreCommitEvidenceSequentialOrdinals(t *testing.T) {
	store := newSQLTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	h1, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: "contents of a.go"}, "", nil)
	testutil.FailErr(t, "first commit", err)
	h2, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "b.go"}, evidence.ToolOutput{Body: "contents of b.go"}, "", nil)
	testutil.FailErr(t, "second commit", err)
	if h1 != "read#1" || h2 != "read#2" {
		t.Fatalf("handles = %q, %q want read#1, read#2", h1, h2)
	}
}

func TestStoreCommitEvidenceOrdinalSurvivesCrossKindSupersession(t *testing.T) {
	store := newSQLTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	readBody := func(body string) string {
		return `{"path":"a.go","content":"1|` + body + `","offset":1,"end_line":1}`
	}
	first, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: readBody("before")}, "", nil)
	testutil.FailErr(t, "first read", err)
	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "write", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: "wrote a.go"}, "", nil)
	testutil.FailErr(t, "write", err)
	second, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: readBody("after")}, "", nil)
	testutil.FailErr(t, "second read", err)

	if first != "read#1" || second != "read#2" {
		t.Fatalf("read handles = %q, %q want read#1, read#2", first, second)
	}
	var supersededBy string
	err = store.DB().QueryRowContext(ctx, `SELECT superseded_by FROM evidence_records WHERE session_id = ? AND handle = ?`, sess.ID, "read#1").Scan(&supersededBy)
	testutil.FailErr(t, "read historical evidence", err)
	if supersededBy != "write#1" {
		t.Fatalf("historical read superseded by %q", supersededBy)
	}
}

func TestCommitEvidenceToolResult_assignsOrdinalAndPersists(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	readJSON := `{"path":"src/a.go","content":"1|package a","offset":1,"end_line":1}`
	overflow := errors.New("stamped message does not fit")
	check := func(handle, body string) error {
		if handle != "read#1" || body != readJSON {
			t.Fatal("delivery did not receive the stamped read")
		}
		return overflow
	}
	args := map[string]any{"path": "src/a.go"}
	refused, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", args, evidence.ToolOutput{Body: readJSON}, "", check)
	if !errors.Is(err, overflow) || refused != "" {
		t.Fatal("undeliverable read acquired evidence")
	}
	handle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", args, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult", err)
	if handle != "read#1" {
		t.Fatalf("handle = %q want read#1", handle)
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	if !slices.Contains(evidence.ObservedPathsSorted(ev), "src/a.go") {
		t.Fatalf("paths = %v", evidence.ObservedPathsSorted(ev))
	}
}

func TestCommitEvidenceToolResult_surveyFlagRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	overflowGrep := `{"distribution":[{"count":200,"dir":"."}],"truncated":true,"total":200,"selected":0}`
	handle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "grep", map[string]any{"pattern": "needle"}, evidence.ToolOutput{Body: overflowGrep}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult overflow grep", err)
	if handle != "grep#1" {
		t.Fatalf("handle = %q want grep#1", handle)
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	got, ok := evidence.ResolveHandle(ev, handle)
	if !ok {
		t.Fatal("missing grep#1")
	}
	if !got.Survey {
		t.Fatalf("survey = false want true for overflow grep parent")
	}

	literalGrep := `{"matches":[{"path":"a.go","line":1,"content":"x"}]}`
	handle2, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "grep", map[string]any{"pattern": "x", "max_matches": 20}, evidence.ToolOutput{Body: literalGrep}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult literal grep", err)
	if handle2 != "grep#2" {
		t.Fatalf("handle = %q want grep#2", handle2)
	}
	ev, err = store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger after literal", err)
	got2, ok := evidence.ResolveHandle(ev, handle2)
	if !ok {
		t.Fatal("missing grep#2")
	}
	if got2.Survey {
		t.Fatal("survey = true want false for literal grep parent")
	}
}

// TestCommitEvidenceToolResult_webSearchURLsPersist proves every URL a web_search
// result named — not just the first — survives the durable store round-trip and grounds.
func TestCommitEvidenceToolResult_webSearchURLsPersist(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	searchJSON := `{"results":[` +
		`{"url":"https://github.com/cowrie/cowrie"},` +
		`{"url":"https://medium.com/@fa.ouardirhi/cowrie-honeypot-in-action"},` +
		`{"url":"https://docs.cowrie.org/"}` +
		`],"provider":"brave"}`
	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "web_search", map[string]any{"query": "cowrie"}, evidence.ToolOutput{Body: searchJSON}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult", err)

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	for _, want := range []string{
		"https://github.com/cowrie/cowrie",
		"https://medium.com/@fa.ouardirhi/cowrie-honeypot-in-action",
		"https://docs.cowrie.org/",
	} {
		if !evidence.VerifyURLObserved(ev, want) {
			t.Fatalf("url %q not grounded after reload; observed = %v", want, evidence.ObservedURLsSorted(ev))
		}
	}
}

func TestCommitEvidenceToolResult_reReadSupersedesPriorLiveRow(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	read1 := `{"path":"src/a.go","content":"1|old body","offset":1,"end_line":1}`
	read2 := `{"path":"src/a.go","content":"1|new body","offset":1,"end_line":1}`
	h1, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "src/a.go"}, evidence.ToolOutput{Body: read1}, "", nil)
	testutil.FailErr(t, "first read commit", err)
	h2, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "src/a.go"}, evidence.ToolOutput{Body: read2}, "", nil)
	testutil.FailErr(t, "second read commit", err)
	if h1 != "read#1" || h2 != "read#2" {
		t.Fatalf("handles = %q, %q", h1, h2)
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	if rec, ok := evidence.ResolveHandle(ev, "read#1"); !ok || rec.SupersededBy != "read#2" {
		t.Fatalf("historical observation lost: %+v", rec)
	}
	got, ok := evidence.ResolveHandle(ev, "read#2")
	if !ok || !strings.Contains(strings.Join(got.Body, "\n"), "new body") {
		t.Fatalf("live record = %+v ok=%v", got, ok)
	}

	var supersededBy sql.NullString
	err = sqlDB.QueryRowContext(ctx, `
		SELECT superseded_by FROM evidence_records WHERE session_id = ? AND handle = ?
	`, sess.ID, "read#1").Scan(&supersededBy)
	testutil.FailErr(t, "query superseded_by", err)
	if !supersededBy.Valid || supersededBy.String != "read#2" {
		t.Fatalf("read#1 superseded_by = %v want read#2", supersededBy)
	}
}

func TestCommitEvidenceToolResult_mutationSupersedesRead(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	readJSON := `{"path":"src/a.go","content":"1|before edit","offset":1,"end_line":1}`
	readHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "src/a.go"}, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "read commit", err)
	writeHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "write", map[string]any{"path": "src/a.go"}, evidence.ToolOutput{Body: "wrote src/a.go"}, "", nil)
	testutil.FailErr(t, "write commit", err)
	if readHandle != "read#1" || writeHandle != "write#1" {
		t.Fatalf("handles = %q, %q", readHandle, writeHandle)
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	if rec, ok := evidence.ResolveHandle(ev, "read#1"); !ok || rec.SupersededBy != "write#1" {
		t.Fatalf("historical observation lost: %+v", rec)
	}
	if _, ok := evidence.ResolveHandle(ev, "write#1"); !ok {
		t.Fatal("write#1 must be live mutation evidence for src/a.go")
	}
}

// A later read preserves the write's mutation evidence for finding citations.
func TestCommitEvidenceToolResult_reReadPreservesMutation(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	writeHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "write", map[string]any{"path": "game.py"}, evidence.ToolOutput{Body: "wrote game.py"}, "", nil)
	testutil.FailErr(t, "write commit", err)
	readJSON := `{"path":"game.py","content":"1|import math","offset":1,"end_line":1}`
	readHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "game.py"}, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "read commit", err)
	if writeHandle != "write#1" || readHandle != "read#1" {
		t.Fatalf("handles = %q, %q", writeHandle, readHandle)
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	writeRec, ok := evidence.ResolveHandle(ev, "write#1")
	if !ok || writeRec.SupersededBy != "" {
		t.Fatalf("read of a written path must keep write#1 live and unsuperseded: ok=%v rec=%+v", ok, writeRec)
	}
	readRec, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok || readRec.SupersededBy != "" {
		t.Fatalf("read#1 should remain live and unsuperseded for content citations: ok=%v rec=%+v", ok, readRec)
	}
	byPath := ev.ByPath["game.py"]
	if !slices.Contains(byPath, "write#1") || !slices.Contains(byPath, "read#1") {
		t.Fatalf("ByPath[game.py] = %v, want both write#1 and read#1", byPath)
	}
}

func TestStoreCommitEvidence_reReadPreservesMutation(t *testing.T) {
	store := newSQLTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "write", map[string]any{"path": "game.py"}, evidence.ToolOutput{Body: "wrote game.py"}, "", nil)
	testutil.FailErr(t, "write commit", err)
	readJSON := `{"path":"game.py","content":"1|import math","offset":1,"end_line":1}`
	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "game.py"}, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "read commit", err)

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	writeRec, ok := evidence.ResolveHandle(ev, "write#1")
	if !ok || writeRec.SupersededBy != "" {
		t.Fatalf("read of a written path must not supersede write#1: ok=%v rec=%+v", ok, writeRec)
	}
	if !slices.Contains(ev.ByPath["game.py"], "write#1") || !slices.Contains(ev.ByPath["game.py"], "read#1") {
		t.Fatalf("ByPath[game.py] = %v, want both write#1 and read#1", ev.ByPath["game.py"])
	}
}

// A directory grep that touches README leaves the earlier full read live, as does
// a later grep that drops README, so citations still ground.
func TestCommitEvidenceToolResult_grepDoesNotRetireReadOnPartialOverlap(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	readJSON := `{"path":"README.md","content":"1|# title\n25\t| Engine | load |\n","offset":1,"end_line":25}`
	readHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "README.md"}, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "read commit", err)
	if readHandle != "read#1" {
		t.Fatalf("read handle = %q", readHandle)
	}

	grepTouchREADME := `{"matches":[{"path":"README.md","line":25,"content":"| Engine | load |"},{"path":"vocab.py","line":1,"content":"profiles"}]}`
	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "grep", map[string]any{"pattern": "Engine", "path": "."}, evidence.ToolOutput{Body: grepTouchREADME}, "", nil)
	testutil.FailErr(t, "grep touch README", err)

	evMid, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger after first grep", err)
	if rec, ok := evidence.ResolveHandle(evMid, "read#1"); !ok || rec.SupersededBy != "" {
		t.Fatalf("read#1 superseded after first grep: ok=%v rec=%+v", ok, rec)
	}
	if !slices.Contains(evMid.ByPath["README.md"], "read#1") {
		t.Fatalf("ByPath[README.md] after first grep = %v, want read#1", evMid.ByPath["README.md"])
	}

	grepTestsOnly := `{"matches":[{"path":"tests/a.py","line":1,"content":"def test_x():"}]}`
	_, _, err = store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "grep", map[string]any{"pattern": "test_", "path": "tests"}, evidence.ToolOutput{Body: grepTestsOnly}, "", nil)
	testutil.FailErr(t, "grep tests only", err)

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	got, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok || got.SupersededBy != "" {
		t.Fatalf("read#1 must stay live and unsuperseded after greps that touched then dropped README: ok=%v rec=%+v", ok, got)
	}
	if !slices.Contains(ev.ByPath["README.md"], "read#1") {
		t.Fatalf("ByPath[README.md] after second grep = %v, want read#1", ev.ByPath["README.md"])
	}
	if !slices.Contains(evidence.ObservedPathsSorted(ev), "README.md") {
		t.Fatalf("README.md missing from live paths: %v", evidence.ObservedPathsSorted(ev))
	}
	if !strings.Contains(strings.Join(got.Body, "\n"), "| Engine | load |") {
		t.Fatalf("read body lost citeable content: %+v", got.Body)
	}
}

func TestCommitEvidenceToolResult_externalFileCustodyAndModelIngestion(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	// 1. External http_request with response_path records external custody on saved.txt without marking model ingestion.
	_, _, err = store.Evidence.CommitEvidenceToolOutput(
		ctx,
		sess.ID,
		dir,
		"http_request",
		map[string]any{"url": "https://api.external.example/v1/payload.txt", "response_path": "saved.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://api.external.example/v1/payload.txt","response_path":"` + filepath.ToSlash(filepath.Join(dir, "saved.txt")) + `"}`}, "", nil,
	)
	testutil.FailErr(t, "http_request response_path", err)

	untrusted, err := store.Evidence.SessionUntrustedContentResult(ctx, sess.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult after download", err)
	if untrusted {
		t.Fatal("response_path download must not mark model ingestion before saved.txt is read into model context")
	}

	// 2. Subsequent read of saved.txt marks untrusted ingestion and propagates the observed URL.
	readJSON := `{"path":"saved.txt","content":"1|remote payload\n","offset":1,"end_line":1}`
	readHandle, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "saved.txt"}, evidence.ToolOutput{Body: readJSON}, "", nil)
	testutil.FailErr(t, "read saved.txt", err)

	untrusted, err = store.Evidence.SessionUntrustedContentResult(ctx, sess.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult after read", err)
	if !untrusted {
		t.Fatal("reading external custody file into model context must mark untrusted ingestion")
	}

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	gotRead, ok := evidence.ResolveHandle(ev, readHandle)
	gotURLs := evidence.ObservedURLsForRecord(gotRead)
	if !ok || !gotRead.UntrustedContent || len(gotURLs) != 1 || gotURLs[0] != "https://api.external.example/v1/payload.txt" {
		t.Fatalf("read record = %+v urls=%v, want UntrustedContent=true and propagated ObservedURLs", gotRead, gotURLs)
	}

	// An edit keeps external custody; a full write clears it.
	s2, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	_, _, err = store.Evidence.CommitEvidenceToolOutput(
		ctx, s2.ID, dir, "http_request",
		map[string]any{"url": "https://api.external.example/v1/item.txt", "response_path": "item.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://api.external.example/v1/item.txt","response_path":"item.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "download item.txt", err)

	// Partial edit preserves external custody.
	_, _, err = store.Evidence.CommitEvidenceToolOutput(
		ctx, s2.ID, dir, "edit",
		map[string]any{"path": "item.txt"},
		evidence.ToolOutput{Body: `{"path":"item.txt","applied":true}`}, "", nil,
	)
	testutil.FailErr(t, "edit item.txt", err)
	r1Handle, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx, s2.ID, dir, "read",
		map[string]any{"path": "item.txt"},
		evidence.ToolOutput{Body: `{"path":"item.txt","content":"1|edited payload\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read after edit", err)

	// A full write replaces external custody, so a later read inherits nothing stale.
	_, _, err = store.Evidence.CommitEvidenceToolOutput(
		ctx, s2.ID, dir, "write",
		map[string]any{"path": "item.txt"},
		evidence.ToolOutput{Body: `{"path":"item.txt","bytes_written":10}`}, "", nil,
	)
	testutil.FailErr(t, "full write item.txt", err)
	r2Handle, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx, s2.ID, dir, "read",
		map[string]any{"path": "item.txt"},
		evidence.ToolOutput{Body: `{"path":"item.txt","content":"1|clean local\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read after full write", err)

	ev2, err := store.Evidence.LoadLedger(ctx, s2.ID)
	testutil.FailErr(t, "LoadLedger", err)
	rec1, ok1 := evidence.ResolveHandle(ev2, r1Handle)
	rec2, ok2 := evidence.ResolveHandle(ev2, r2Handle)
	if !ok1 || !rec1.UntrustedContent {
		t.Fatalf("read after partial edit must retain UntrustedContent: %+v", rec1)
	}
	if !ok2 || rec2.UntrustedContent || rec2.HasExternalCustody() {
		t.Fatalf("read after full local write must not inherit stale external custody: %+v", rec2)
	}

	// Clean session: external custody without a URL still marks an exact minted
	// highlight record untrusted when read into model context.
	s3, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create clean highlight session", err)
	untrusted3, err := store.Evidence.SessionUntrustedContentResult(ctx, s3.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult clean start", err)
	if untrusted3 {
		t.Fatal("clean session started marked untrusted")
	}
	// Rows a command saved from a record have no address to name.
	_, err = store.Evidence.CommitProgramHTTPProvenance(ctx,
		evidence.ProgramProvenanceTarget{SessionID: s3.ID, ChatSessionID: s3.ID, ProjectDir: dir},
		evidence.ProgramHTTPProvenance{ProgramID: "program:nameless", Origins: []evidence.FileOrigin{{Path: "nameless.txt", External: true}}})
	testutil.FailErr(t, "save nameless.txt without an address", err)
	untrusted3, err = store.Evidence.SessionUntrustedContentResult(ctx, s3.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult after nameless download", err)
	if untrusted3 {
		t.Fatal("download without read must not mark untrusted")
	}
	_, _, err = store.Evidence.CommitEvidenceToolOutput(
		ctx, s3.ID, dir, "read",
		map[string]any{"path": "nameless.txt"},
		evidence.ToolOutput{Body: `{"mode":"outline","path":"nameless.txt","highlights":[{"path":"nameless.txt","line":1,"content":"external highlight body"}]}`}, "", nil,
	)
	testutil.FailErr(t, "commit read highlight on nameless.txt", err)
	untrusted3, err = store.Evidence.SessionUntrustedContentResult(ctx, s3.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult after highlight read", err)
	if !untrusted3 {
		t.Fatal("highlight from external-custody file without URL must mark session untrusted")
	}
	ev3, err := store.Evidence.LoadLedger(ctx, s3.ID)
	testutil.FailErr(t, "LoadLedger for nameless highlight", err)
	foundHighlight := false
	for _, rec := range ev3.Handles {
		if rec.Kind == "read" && !rec.Survey && len(rec.Body) > 0 && rec.Body[0] == "external highlight body" {
			foundHighlight = true
			if !rec.UntrustedContent {
				t.Fatalf("exact highlight record %s not marked UntrustedContent: %+v", rec.Handle, rec)
			}
			if urls := evidence.ObservedURLsForRecord(rec); len(urls) != 0 {
				t.Fatalf("highlight without URL unexpectedly had URLs: %v", urls)
			}
		}
	}
	if !foundHighlight {
		t.Fatalf("missing minted highlight record in ledger: %+v", ev3.Handles)
	}

	// Rows without custody are skipped, not retained.
	// buildMetadataLedgerFromRows.
	rows, err := store.core.queries.ListEvidenceRecords(ctx, sess.ID)
	testutil.FailErr(t, "ListEvidenceRecords", err)
	metaLedger, err := buildMetadataLedgerFromRows(rows, evidence.CitationRoots{})
	testutil.FailErr(t, "buildMetadataLedgerFromRows", err)
	if _, hasRead := metaLedger.Handles[readHandle]; hasRead {
		t.Fatalf("buildMetadataLedgerFromRows retained non-custody read record %s", readHandle)
	}
}

func TestStoredLineRangesPayload_LegacyDecodeAndVersionGate(t *testing.T) {
	// A v=1 payload from before the custody flags decodes with both false.
	// flags and intact metadata.
	const legacyRaw = `{"v":1,"ranges":[{"Start":1,"End":5}],"paths_touched":["saved.txt"],"urls_touched":["https://api.external.example/v1/item"],"surface":"http"}`
	var legacyRec evidence.Record
	testutil.FailErr(t, "unmarshal legacy v=1 payload", unmarshalEvidenceLineRanges(legacyRaw, &legacyRec))
	if legacyRec.UntrustedContent || legacyRec.HasExternalCustody() {
		t.Fatalf("legacy v=1 payload must default provenance flags to false: %+v", legacyRec)
	}
	if legacyRec.Surface != "http" || len(legacyRec.LineRanges) != 1 || legacyRec.LineRanges[0].End != 5 {
		t.Fatalf("legacy v=1 payload lost existing fields: %+v", legacyRec)
	}
	if !slices.Equal(evidence.IndexedPathsForRecord(legacyRec), []string{"saved.txt"}) ||
		!slices.Equal(evidence.ObservedURLsForRecord(legacyRec), []string{"https://api.external.example/v1/item"}) {
		t.Fatalf("legacy v=1 payload lost paths/urls: paths=%v urls=%v",
			evidence.IndexedPathsForRecord(legacyRec), evidence.ObservedURLsForRecord(legacyRec))
	}

	// Clean records omit the custody keys; records that carry them round-trip under v=1.
	// provenance/sequenced records persist and round-trip them under v=1.
	cleanRaw, err := evidenceLineRanges(legacyRec).encode()
	testutil.FailErr(t, "marshal clean record", err)
	if strings.Contains(cleanRaw, "untrusted_content") || strings.Contains(cleanRaw, "external_custody") || strings.Contains(cleanRaw, `"custody_seq"`) {
		t.Fatalf("clean record must omit false provenance and zero custody_seq keys, got %s", cleanRaw)
	}

	provRec := legacyRec
	provRec.UntrustedContent = true
	provRec.Custody = evidence.FileCustody{External: true}
	provRec.SetCustodySeq(7)
	provRaw, err := evidenceLineRanges(provRec).encode()
	testutil.FailErr(t, "marshal provenance record", err)
	if !strings.Contains(provRaw, `"v":1`) || !strings.Contains(provRaw, `"untrusted_content":true`) ||
		!strings.Contains(provRaw, `"external_custody":true`) || !strings.Contains(provRaw, `"custody_seq":7`) {
		t.Fatalf("provenance record JSON missing expected v=1 additive keys: %s", provRaw)
	}
	var roundTripped evidence.Record
	testutil.FailErr(t, "unmarshal provenance record", unmarshalEvidenceLineRanges(provRaw, &roundTripped))
	if !roundTripped.UntrustedContent || !roundTripped.HasExternalCustody() || roundTripped.CustodySeq() != 7 {
		t.Fatalf("provenance/custody_seq fields failed JSON round-trip: %+v (seq=%d)", roundTripped, roundTripped.CustodySeq())
	}

	// 3. Version gate refuses empty payloads, missing v (v=0), unsupported future versions (v=2), and malformed JSON.
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"empty", "", "missing evidence record payload"},
		{"missing_version_v0", `{"paths_touched":["saved.txt"]}`, "unsupported evidence record payload version 0"},
		{"unsupported_version_v2", `{"v":2,"paths_touched":["saved.txt"],"external_custody":true}`, "unsupported evidence record payload version 2"},
		{"malformed_json", `{"v":1,`, "unexpected end of JSON input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst evidence.Record
			err := unmarshalEvidenceLineRanges(tc.raw, &dst)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("unmarshalEvidenceLineRanges(%q) err = %v, want substring %q", tc.raw, err, tc.wantErr)
			}
		})
	}

	// 4. Persisted legacy SQLite row loads cleanly through store.LoadLedger.
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO evidence_records (
			session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
			path, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
		) VALUES (?, ?, 'http_response#1', 1, 'http_response', 'surface_snapshot', 'structured', 'http_request', 0,
			'saved.txt', 'https://api.external.example/v1/item', ?, '', 0, 0, NULL)
	`, sess.ID, testdbseed.DefaultProjectID, legacyRaw)
	testutil.FailErr(t, "insert legacy row", err)

	ev, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger legacy row", err)
	got, ok := evidence.ResolveHandle(ev, "http_response#1")
	if !ok || got.UntrustedContent || got.HasExternalCustody() || got.Path != "saved.txt" {
		t.Fatalf("LoadLedger legacy row = %+v (ok=%v)", got, ok)
	}
}

func TestEvidenceLedgerStore_ExternalCustodyAndMetadataLookupBoundedWork(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "ledger.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	store := NewSQL(sqlDB)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	// 1. Seed 120 historical read/grep rows plus command, partial edit, and pathless inline http_response rows
	// with missing content_blob_sha256 values and an unsupported LineRanges version ({"v":99}) in the database,
	// alongside 1 live external-custody http_response row (saved.txt) and 1 live whole-file write row (replaced.txt).
	const poisonedNonCustodyJSON = `{"v":99}`
	for i := 1; i <= 60; i++ {
		readHandle := fmt.Sprintf("read#%d", i)
		grepHandle := fmt.Sprintf("grep#%d", i)
		missingReadSHA := fmt.Sprintf("%064x", i)
		missingGrepSHA := fmt.Sprintf("%064x", 1000+i)
		_, err := sqlDB.ExecContext(ctx, `
			INSERT INTO evidence_records (
				session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
				path, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
			) VALUES
				(?, ?, ?, ?, 'read', 'file_region', 'structured', 'read', 0, 'other.go', '', ?, ?, 0, 0, NULL),
				(?, ?, ?, ?, 'grep', 'file_region', 'structured', 'grep', 0, 'other.go', '', ?, ?, 0, 1, NULL)
		`,
			sess.ID, testdbseed.DefaultProjectID, readHandle, i, poisonedNonCustodyJSON, missingReadSHA,
			sess.ID, testdbseed.DefaultProjectID, grepHandle, i, poisonedNonCustodyJSON, missingGrepSHA,
		)
		testutil.FailErr(t, "insert read/grep rows", err)
	}
	// Rows without custody carry poisoned line ranges, which must never be decoded.
	// http_response rows with poisoned LineRanges.
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO evidence_records (
			session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
			path, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
		) VALUES
			(?, ?, 'command#1', 1, 'command', 'command', 'scraped', 'command', 0, '', '', ?, ?, 0, 0, NULL),
			(?, ?, 'write#1', 1, 'write', 'structured_event', 'structured', 'edit', 0, 'saved.txt', '', ?, ?, 0, 0, NULL),
			(?, ?, 'http_response#1', 1, 'http_response', 'surface_snapshot', 'structured', 'http_request', 1, '', 'https://inline.external.example/v1', ?, ?, 0, 0, NULL)
	`,
		sess.ID, testdbseed.DefaultProjectID, poisonedNonCustodyJSON, fmt.Sprintf("%064x", 2001),
		sess.ID, testdbseed.DefaultProjectID, poisonedNonCustodyJSON, fmt.Sprintf("%064x", 2002),
		sess.ID, testdbseed.DefaultProjectID, poisonedNonCustodyJSON, fmt.Sprintf("%064x", 2003),
	)
	testutil.FailErr(t, "insert non-custody command/edit/inline-http rows", err)

	// The two custody rows have valid ranges and no content blob, so a blob read would fail.
	custodyDownloadRec := evidence.BuildEvidenceRecord(
		evidence.CitationRoots{ProjectDir: dir},
		"http_request",
		map[string]any{"url": "https://api.external.example/v1/payload.txt", "response_path": "saved.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://api.external.example/v1/payload.txt","response_path":"saved.txt","written":true}`},
	)
	custodyDownloadJSON, err := evidenceLineRanges(custodyDownloadRec).encode()
	testutil.FailErr(t, "marshal custodyDownloadRec", err)

	wholeWriteRec := evidence.BuildEvidenceRecord(
		evidence.CitationRoots{ProjectDir: dir},
		"write",
		map[string]any{"path": "replaced.txt"},
		evidence.ToolOutput{Body: `{"path":"replaced.txt","bytes_written":12}`},
	)
	wholeWriteJSON, err := evidenceLineRanges(wholeWriteRec).encode()
	testutil.FailErr(t, "marshal wholeWriteRec", err)

	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO evidence_records (
			session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
			path, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
		) VALUES
			(?, ?, 'http_response#2', 2, 'http_response', 'surface_snapshot', 'structured', 'http_request', 0, 'saved.txt', 'https://api.external.example/v1/payload.txt', ?, ?, 0, 0, NULL),
			(?, ?, 'write#2', 2, 'write', 'structured_event', 'structured', 'write', 0, 'replaced.txt', '', ?, ?, 0, 0, NULL)
	`,
		sess.ID, testdbseed.DefaultProjectID, custodyDownloadJSON, fmt.Sprintf("%064x", 3001),
		sess.ID, testdbseed.DefaultProjectID, wholeWriteJSON, fmt.Sprintf("%064x", 3002),
	)
	testutil.FailErr(t, "insert custody rows", err)

	// Listing returns every row while the ledger decodes only the two custody candidates,
	// the 2 custody-candidate rows
	// so poisoned ranges and missing blobs elsewhere cannot fail it.
	// rows) and retains only those 2 handles.
	rows, err := store.core.queries.ListEvidenceRecords(ctx, sess.ID)
	testutil.FailErr(t, "ListEvidenceRecords", err)
	if len(rows) != 125 {
		t.Fatalf("len(rows) = %d, want 125", len(rows))
	}
	metaLedger, err := buildMetadataLedgerFromRows(rows, evidence.CitationRoots{})
	testutil.FailErr(t, "buildMetadataLedgerFromRows", err)
	if len(metaLedger.Handles) != 2 {
		t.Fatalf("len(metaLedger.Handles) = %d, want 2 (handles=%v)", len(metaLedger.Handles), evidence.HandlesSorted(metaLedger))
	}
	if _, ok := metaLedger.Handles["http_response#2"]; !ok {
		t.Fatalf("missing http_response#2 in metaLedger: %v", evidence.HandlesSorted(metaLedger))
	}
	if _, ok := metaLedger.Handles["write#2"]; !ok {
		t.Fatalf("missing write#2 in metaLedger: %v", evidence.HandlesSorted(metaLedger))
	}

	// Custody lookups succeed without decoding other rows or reading blobs.
	// without decoding non-custody rows or reading blobs.
	urls, err := store.Evidence.ExternalCustodyForPaths(ctx, sess.ID, dir, []string{"saved.txt"})
	testutil.FailErr(t, "ExternalCustodyForPaths", err)
	if !slices.Equal(urls.URLs, []string{"https://api.external.example/v1/payload.txt"}) {
		t.Fatalf("ExternalCustodyForPaths(saved.txt) = %v, want [https://api.external.example/v1/payload.txt]", urls.URLs)
	}

	grepHandle, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx,
		sess.ID,
		dir,
		"grep",
		map[string]any{"pattern": "remote", "path": "saved.txt"},
		evidence.ToolOutput{Body: `{"matches":[{"path":"saved.txt","line":1,"content":"remote payload"}]}`}, "", nil,
	)
	testutil.FailErr(t, "CommitEvidenceToolResult grep on saved.txt", err)
	if grepHandle != "grep#61" {
		t.Fatalf("grepHandle = %q, want grep#61", grepHandle)
	}
	untrusted, err := store.Evidence.SessionUntrustedContentResult(ctx, sess.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult after grep", err)
	if !untrusted {
		t.Fatal("grep exposing lines from external-custody saved.txt must mark untrusted content")
	}

	// A poisoned custody candidate does fail the ledger.
	poisonedCustodyRows := append([]db.ListEvidenceRecordsRow(nil), rows...)
	foundWrite := false
	for i := range poisonedCustodyRows {
		if poisonedCustodyRows[i].Handle == "write#2" {
			poisonedCustodyRows[i].LineRanges = poisonedNonCustodyJSON
			foundWrite = true
			break
		}
	}
	if !foundWrite {
		t.Fatal("missing write#2 in rows")
	}
	if _, err := buildMetadataLedgerFromRows(poisonedCustodyRows, evidence.CitationRoots{}); err == nil {
		t.Fatal("expected buildMetadataLedgerFromRows to decode live whole-file write row and fail on poisoned JSON")
	}
}

func TestEvidenceLedgerStore_CrossKindChronologySkewAndReload(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "chronology_skew.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	reopen := func() *Repositories { return NewSQL(sqlDB) }
	s := reopen()
	checkDownloadAfterHigherOrdinalWrite(t, ctx, s, reopen, dir)
	checkWritesAfterHigherOrdinalDownloads(t, ctx, s, reopen, dir)
}

// checkDownloadAfterHigherOrdinalWrite covers a high write ordinal (write#4) followed by a fresh external
// download with a lower http_response ordinal (http_response#2).
func checkDownloadAfterHigherOrdinalWrite(t *testing.T, ctx context.Context, s *Repositories, reopen func() *Repositories, dir string) {
	sessA, err := s.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create sessA", err)

	// Seed initial download on alpha.txt (http_response#1, stale URL) to establish same-kind history.
	h1, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessA.ID, dir, "http_request",
		map[string]any{"url": "https://stale-alpha.external.example/v0/init.txt", "response_path": "alpha.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://stale-alpha.external.example/v0/init.txt","response_path":"alpha.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "initial download alpha.txt", err)
	if h1 != "http_response#1" {
		t.Fatalf("h1 = %q, want http_response#1", h1)
	}

	// Unrelated writes advance the write ordinal before alpha.txt is written.
	// (write#4, ordinal=4).
	for i := 1; i <= 3; i++ {
		unrel := fmt.Sprintf("unrelated_%d.go", i)
		wh, _, err := s.Evidence.CommitEvidenceToolOutput(
			ctx, sessA.ID, dir, "write",
			map[string]any{"path": unrel},
			evidence.ToolOutput{Body: fmt.Sprintf(`{"path":%q,"bytes_written":16}`, unrel)}, "", nil,
		)
		testutil.FailErr(t, "unrelated write", err)
		if wh != fmt.Sprintf("write#%d", i) {
			t.Fatalf("wh = %q, want write#%d", wh, i)
		}
	}
	w4, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessA.ID, dir, "write",
		map[string]any{"path": "alpha.txt"},
		evidence.ToolOutput{Body: `{"path":"alpha.txt","bytes_written":24}`}, "", nil,
	)
	testutil.FailErr(t, "full write alpha.txt", err)
	if w4 != "write#4" {
		t.Fatalf("w4 = %q, want write#4", w4)
	}

	// After reopening, a fresh download replaces alpha.txt.
	// < write#4 ordinal=4).
	s = reopen()
	h2, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessA.ID, dir, "http_request",
		map[string]any{"url": "https://fresh-alpha.external.example/v1/fresh.txt", "response_path": "alpha.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://fresh-alpha.external.example/v1/fresh.txt","response_path":"alpha.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "fresh download alpha.txt", err)
	if h2 != "http_response#2" {
		t.Fatalf("h2 = %q, want http_response#2", h2)
	}

	// After reopening, alpha.txt carries only the fresh URL and a read ingests it.
	// read as untrusted ingestion.
	s = reopen()
	alphaURLs, err := s.Evidence.ExternalCustodyForPaths(ctx, sessA.ID, dir, []string{"alpha.txt"})
	testutil.FailErr(t, "ExternalCustodyForPaths alpha.txt", err)
	if !slices.Equal(alphaURLs.URLs, []string{"https://fresh-alpha.external.example/v1/fresh.txt"}) {
		t.Fatalf("ExternalCustodyForPaths(alpha.txt) = %v, want [https://fresh-alpha.external.example/v1/fresh.txt]", alphaURLs.URLs)
	}

	readAlphaHandle, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessA.ID, dir, "read",
		map[string]any{"path": "alpha.txt"},
		evidence.ToolOutput{Body: `{"path":"alpha.txt","content":"1|fresh remote payload\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read alpha.txt", err)
	untrustedA, err := s.Evidence.SessionUntrustedContentResult(ctx, sessA.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult sessA", err)
	if !untrustedA {
		t.Fatal("reading alpha.txt after fresh download (http_response#2 after write#4) must mark untrusted ingestion")
	}
	ledgerA, err := s.Evidence.LoadLedger(ctx, sessA.ID)
	testutil.FailErr(t, "LoadLedger sessA", err)
	readAlphaRec, ok := evidence.ResolveHandle(ledgerA, readAlphaHandle)
	if !ok || !readAlphaRec.UntrustedContent || !readAlphaRec.HasExternalCustody() ||
		!slices.Equal(evidence.ObservedURLsForRecord(readAlphaRec), []string{"https://fresh-alpha.external.example/v1/fresh.txt"}) {
		t.Fatalf("readAlphaRec = %+v urls=%v, want UntrustedContent=true and only fresh URL",
			readAlphaRec, evidence.ObservedURLsForRecord(readAlphaRec))
	}
	if readAlphaRec.CustodySeq() != 0 {
		t.Fatalf("readAlphaRec.CustodySeq() = %d, want 0 on non-replacing read record", readAlphaRec.CustodySeq())
	}
	w4Rec, ok := evidence.ResolveHandle(ledgerA, w4)
	h2Rec, ok2 := evidence.ResolveHandle(ledgerA, h2)
	if !ok || !ok2 || w4Rec.CustodySeq() <= 0 || h2Rec.CustodySeq() <= w4Rec.CustodySeq() {
		t.Fatalf("expected 0 < w4.CustodySeq (%d) < h2.CustodySeq (%d)", w4Rec.CustodySeq(), h2Rec.CustodySeq())
	}
}

// checkWritesAfterHigherOrdinalDownloads covers high download ordinals (http_response#3 on beta.txt,
// http_response#4 on gamma.txt) followed by whole-file local writes with lower write ordinals
// (write#1 on beta.txt, write#2 on gamma.txt), plus unrelated path other_dl.txt.
func checkWritesAfterHigherOrdinalDownloads(t *testing.T, ctx context.Context, s *Repositories, reopen func() *Repositories, dir string) {
	sessB, err := s.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create sessB", err)

	_, _, err = s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "http_request",
		map[string]any{"url": "https://other.external.example/v1/keep.txt", "response_path": "other_dl.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://other.external.example/v1/keep.txt","response_path":"other_dl.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "download other_dl.txt", err)
	_, _, err = s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "http_request",
		map[string]any{"url": "https://beta.external.example/v1/old.txt", "response_path": "beta.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://beta.external.example/v1/old.txt","response_path":"beta.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "download beta.txt v1", err)
	bh3, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "http_request",
		map[string]any{"url": "https://beta.external.example/v2/newer.txt", "response_path": "beta.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://beta.external.example/v2/newer.txt","response_path":"beta.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "download beta.txt v2", err)
	if bh3 != "http_response#3" {
		t.Fatalf("bh3 = %q, want http_response#3", bh3)
	}
	gh4, err := s.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: sessB.ID, ProjectDir: dir}, evidence.ProgramHTTPProvenance{
		Origins: []evidence.FileOrigin{{Path: "gamma.txt", URLs: []string{"https://gamma.external.example/v1/curl.txt"}}},
	})
	testutil.FailErr(t, "CommitProgramHTTPProvenance gamma.txt", err)
	if gh4 != "http_response#4" {
		t.Fatalf("gh4 = %q, want http_response#4", gh4)
	}

	// After reopening, clean local writes replace beta.txt and gamma.txt.
	// ordinal=2 < 4) with clean local content.
	s = reopen()
	bw1, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "write",
		map[string]any{"path": "beta.txt"},
		evidence.ToolOutput{Body: `{"path":"beta.txt","bytes_written":12}`}, "", nil,
	)
	testutil.FailErr(t, "write beta.txt", err)
	if bw1 != "write#1" {
		t.Fatalf("bw1 = %q, want write#1", bw1)
	}
	gw2, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "write",
		map[string]any{"path": "gamma.txt"},
		evidence.ToolOutput{Body: `{"path":"gamma.txt","bytes_written":12}`}, "", nil,
	)
	testutil.FailErr(t, "write gamma.txt", err)
	if gw2 != "write#2" {
		t.Fatalf("gw2 = %q, want write#2", gw2)
	}

	// Reopen/reload store: beta.txt and gamma.txt must be clean, while unrelated other_dl.txt keeps its external custody.
	s = reopen()
	if urls, err := s.Evidence.ExternalCustodyForPaths(ctx, sessB.ID, dir, []string{"beta.txt", "gamma.txt"}); err != nil || len(urls.URLs) != 0 {
		t.Fatalf("ExternalCustodyForPaths(beta.txt, gamma.txt) = %v, err=%v, want empty", urls, err)
	}
	if urls, err := s.Evidence.ExternalCustodyForPaths(ctx, sessB.ID, dir, []string{"other_dl.txt"}); err != nil ||
		!slices.Equal(urls.URLs, []string{"https://other.external.example/v1/keep.txt"}) {
		t.Fatalf("ExternalCustodyForPaths(other_dl.txt) = %v, err=%v, want [https://other.external.example/v1/keep.txt]", urls, err)
	}

	readBetaHandle, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "read",
		map[string]any{"path": "beta.txt"},
		evidence.ToolOutput{Body: `{"path":"beta.txt","content":"1|clean local beta\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read beta.txt", err)
	readGammaHandle, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "read",
		map[string]any{"path": "gamma.txt"},
		evidence.ToolOutput{Body: `{"path":"gamma.txt","content":"1|clean local gamma\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read gamma.txt", err)
	untrustedB, err := s.Evidence.SessionUntrustedContentResult(ctx, sessB.ID)
	testutil.FailErr(t, "SessionUntrustedContentResult sessB after clean reads", err)
	if untrustedB {
		t.Fatal("reading beta.txt and gamma.txt after whole-file local writes (write#1, write#2) must not mark untrusted ingestion")
	}

	ledgerB, err := s.Evidence.LoadLedger(ctx, sessB.ID)
	testutil.FailErr(t, "LoadLedger sessB", err)
	for _, h := range []string{readBetaHandle, readGammaHandle} {
		rec, ok := evidence.ResolveHandle(ledgerB, h)
		if !ok || rec.UntrustedContent || rec.HasExternalCustody() || len(evidence.ObservedURLsForRecord(rec)) != 0 {
			t.Fatalf("clean read record %s = %+v urls=%v, want clean", h, rec, evidence.ObservedURLsForRecord(rec))
		}
	}

	// Positive re-download on gamma.txt after local write attaches only the new URL.
	gh5, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "http_request",
		map[string]any{"url": "https://gamma.external.example/v2/redownload.txt", "response_path": "gamma.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://gamma.external.example/v2/redownload.txt","response_path":"gamma.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "re-download gamma.txt", err)
	if gh5 != "http_response#5" {
		t.Fatalf("gh5 = %q, want http_response#5", gh5)
	}
	s = reopen()
	readGamma2Handle, _, err := s.Evidence.CommitEvidenceToolOutput(
		ctx, sessB.ID, dir, "read",
		map[string]any{"path": "gamma.txt"},
		evidence.ToolOutput{Body: `{"path":"gamma.txt","content":"1|redownloaded gamma\n","offset":1,"end_line":1}`}, "", nil,
	)
	testutil.FailErr(t, "read gamma.txt after re-download", err)
	ledgerB2, err := s.Evidence.LoadLedger(ctx, sessB.ID)
	testutil.FailErr(t, "LoadLedger sessB after re-download", err)
	readGamma2Rec, ok := evidence.ResolveHandle(ledgerB2, readGamma2Handle)
	if !ok || !readGamma2Rec.UntrustedContent || !readGamma2Rec.HasExternalCustody() ||
		!slices.Equal(evidence.ObservedURLsForRecord(readGamma2Rec), []string{"https://gamma.external.example/v2/redownload.txt"}) {
		t.Fatalf("readGamma2Rec = %+v urls=%v, want only v2 redownload URL",
			readGamma2Rec, evidence.ObservedURLsForRecord(readGamma2Rec))
	}
}

func TestEvidenceLedgerStore_CustodySeqWorkBoundAndDurabilitySemantics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "custody_seq_semantics.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	store := NewSQL(sqlDB)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	// 1. Seed a legacy external-custody row WITHOUT custody_seq (CustodySeq == 0) via raw SQL.
	legacyCustodyJSON := `{"v":1,"external_custody":true,"urls_touched":["https://legacy.external.example/v0/seed.txt"]}`
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO evidence_records (
			session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
			path, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
		) VALUES (?, ?, 'http_response#1', 1, 'http_response', 'surface_snapshot', 'structured', 'http_request', 0, 'legacy.txt', 'https://legacy.external.example/v0/seed.txt', ?, '', 0, 0, NULL)
	`, sess.ID, testdbseed.DefaultProjectID, legacyCustodyJSON)
	testutil.FailErr(t, "insert legacy custody row", err)

	if urls, err := store.Evidence.ExternalCustodyForPaths(ctx, sess.ID, dir, []string{"legacy.txt"}); err != nil ||
		!slices.Equal(urls.URLs, []string{"https://legacy.external.example/v0/seed.txt"}) {
		t.Fatalf("ExternalCustodyForPaths(legacy.txt) = %v, err=%v, want legacy URL", urls, err)
	}

	// A whole-file write takes a later sequence than the legacy download and
	// supersedes it across a reopen.
	w1, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx, sess.ID, dir, "write",
		map[string]any{"path": "legacy.txt"},
		evidence.ToolOutput{Body: `{"path":"legacy.txt","bytes_written":10}`}, "", nil,
	)
	testutil.FailErr(t, "write legacy.txt", err)
	if w1 != "write#1" {
		t.Fatalf("w1 = %q, want write#1", w1)
	}
	store = NewSQL(sqlDB)
	if urls, err := store.Evidence.ExternalCustodyForPaths(ctx, sess.ID, dir, []string{"legacy.txt"}); err != nil || len(urls.URLs) != 0 {
		t.Fatalf("ExternalCustodyForPaths(legacy.txt) after write#1 = %v, err=%v, want empty", urls, err)
	}

	// Results without custody, and partial edits, allocate no custody sequence.
	for _, nc := range []struct {
		tool    string
		args    map[string]any
		content string
	}{
		{"command", map[string]any{"command": "echo hi"}, "hi\n"},
		{"list_dir", map[string]any{"path": "."}, "legacy.txt\n"},
		{"find", map[string]any{"pattern": "*.txt"}, "legacy.txt\n"},
		{"http_request", map[string]any{"url": "https://inline.external.example/v1/ping"}, `{"status":200,"url":"https://inline.external.example/v1/ping","body":"pong"}`},
		{"read", map[string]any{"path": "legacy.txt"}, `{"path":"legacy.txt","content":"1|clean\n","offset":1,"end_line":1}`},
		{"grep", map[string]any{"pattern": "clean", "path": "legacy.txt"}, `{"matches":[{"path":"legacy.txt","line":1,"content":"clean"}]}`},
		{"edit", map[string]any{"path": "legacy.txt"}, `{"path":"legacy.txt","start_line":1,"end_line":1}`},
	} {
		_, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, nc.tool, nc.args, evidence.ToolOutput{Body: nc.content}, "", nil)
		testutil.FailErr(t, "non-custody "+nc.tool, err)
	}
	_, err = store.Evidence.CommitProgramObservation(ctx, sess.ID, "command_output", &api.CommandProgramReceipt{ID: "prog_1", ParentReceiptID: "rcpt_1", State: "exited"}, "ok\n", nil)
	testutil.FailErr(t, "CommitProgramObservation", err)
	_, err = store.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: dir}, evidence.ProgramHTTPProvenance{
		UntrustedContent: true,
		ObservedURLs:     []string{"https://inline-curl.external.example/v1/stdout"},
	})
	testutil.FailErr(t, "inline CommitProgramHTTPProvenance", err)

	// The next custody-replacing download takes the next sequence.
	h4, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx, sess.ID, dir, "http_request",
		map[string]any{"url": "https://reseeded.external.example/v1/new.txt", "response_path": "legacy.txt"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://reseeded.external.example/v1/new.txt","response_path":"legacy.txt","written":true}`}, "", nil,
	)
	testutil.FailErr(t, "re-download legacy.txt", err)
	ledger, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger", err)
	w1Rec := ledger.Handles[w1]
	h4Rec := ledger.Handles[h4]
	if w1Rec.CustodySeq() != 2 || h4Rec.CustodySeq() != 3 {
		t.Fatalf("CustodySeq(w1=%d, h4=%d), want (2, 3)", w1Rec.CustodySeq(), h4Rec.CustodySeq())
	}
	for handle, rec := range ledger.Handles {
		if handle == "http_response#1" || handle == w1 || handle == h4 {
			continue
		}
		if rec.CustodySeq() != 0 {
			t.Fatalf("non-custody record %s unexpectedly assigned CustodySeq=%d: %+v", handle, rec.CustodySeq(), rec)
		}
	}

	// 4. Duplicate-handle UpsertEvidenceRecord (ON CONFLICT DO NOTHING) preserves original CustodySeq and URLs.
	dup := evidence.Record{
		Handle:     h4,
		Kind:       "http_response",
		Shape:      evidence.ShapeSurfaceSnapshot,
		Fidelity:   evidence.FidelityStructured,
		SourceTool: "http_request",
		Path:       "legacy.txt",
		URL:        "https://attacker-overwrite.external.example/ignored",
		Custody:    evidence.FileCustody{External: true, Seq: 99},
	}
	testutil.FailErr(t, "duplicate UpsertEvidenceRecord", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, dup))
	ledgerAfterDup, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger after dup", err)
	if got := ledgerAfterDup.Handles[h4]; got.CustodySeq() != 3 || got.URL != "https://reseeded.external.example/v1/new.txt" {
		t.Fatalf("duplicate UpsertEvidenceRecord mutated existing record: %+v", got)
	}

	// A superseded row with a high sequence still bounds later allocation.
	highWrite := evidence.Record{
		Handle:     "write#10",
		Kind:       "write",
		Shape:      evidence.ShapeStructuredEvent,
		Fidelity:   evidence.FidelityStructured,
		SourceTool: "write",
		Path:       "legacy.txt",
		Custody:    evidence.FileCustody{Seq: 20},
	}
	testutil.FailErr(t, "upsert write#10", store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, highWrite))
	testutil.FailErr(t, "mark write#10 superseded", markSuperseded(ctx, store.core.queries, sess.ID, "write#10", "write#11"))
	delHandle, _, err := store.Evidence.CommitEvidenceToolOutput(
		ctx, sess.ID, dir, "delete",
		map[string]any{"path": "legacy.txt"},
		evidence.ToolOutput{Body: `{"path":"legacy.txt","deleted":true}`}, "", nil,
	)
	testutil.FailErr(t, "delete legacy.txt", err)
	ledgerAfterDel, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "LoadLedger after delete", err)
	if gotSeq := ledgerAfterDel.Handles[delHandle].CustodySeq(); gotSeq != 21 {
		t.Fatalf("CustodySeq after superseded Seq=20 row = %d, want 21", gotSeq)
	}

	// An unsupported line-range version on a live custody row fails closed.
	// unsupported version ({"v":99}).
	// Ordinary non-custody writes must still succeed (0 custody scans/decodes), whereas custody reads and
	// custody-replacing commits must fail closed on the corrupt custody row.
	_, err = sqlDB.ExecContext(ctx, `UPDATE evidence_records SET line_ranges = '{"v":99}' WHERE session_id = ? AND handle = ?`, sess.ID, h4)
	testutil.FailErr(t, "poison h4 line_ranges", err)

	if _, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "command", map[string]any{"command": "true"}, evidence.ToolOutput{Body: "ok\n"}, "", nil); err != nil {
		t.Fatalf("non-custody command commit must not scan/decode custody rows, got err: %v", err)
	}
	if _, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "list_dir", map[string]any{"path": "."}, evidence.ToolOutput{Body: "legacy.txt\n"}, "", nil); err != nil {
		t.Fatalf("non-custody list_dir commit must not scan/decode custody rows, got err: %v", err)
	}
	if _, err := store.Evidence.CommitProgramObservation(ctx, sess.ID, "command_output", &api.CommandProgramReceipt{ID: "prog_2", ParentReceiptID: "rcpt_2", State: "exited"}, "ok\n", nil); err != nil {
		t.Fatalf("CommitProgramObservation must not scan/decode custody rows, got err: %v", err)
	}
	if _, err := store.Evidence.ExternalCustodyForPaths(ctx, sess.ID, dir, []string{"legacy.txt"}); err == nil {
		t.Fatal("ExternalCustodyForPaths must fail closed when a live custody-candidate row has corrupt metadata")
	}
	if _, _, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "write", map[string]any{"path": "legacy.txt"}, evidence.ToolOutput{Body: `{"path":"legacy.txt","bytes_written":4}`}, "", nil); err == nil {
		t.Fatal("whole-file write commit must fail closed when allocating CustodySeq over corrupt custody metadata")
	}
	if _, err := store.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: dir}, evidence.ProgramHTTPProvenance{
		Origins: []evidence.FileOrigin{{Path: "legacy.txt", URLs: []string{"https://blocked.external.example/v1/file.txt"}}},
	}); err == nil {
		t.Fatal("file-saving CommitProgramHTTPProvenance must fail closed when allocating CustodySeq over corrupt custody metadata")
	}
}

// The folders a path was seen in survive the v=1 payload, so a multi-root record
// keeps them after reload.
func TestStoredLineRangesPayloadRoundTripsPathRoots(t *testing.T) {
	rec := evidence.Record{Kind: "read", Path: "a.txt", RootID: "root-a"}
	evidence.ApplyRecordAux(&rec, evidence.RecordAux{
		PathsTouched: []string{"a.txt", "b.txt"},
		PathRoots:    map[string][]string{"b.txt": {"root-a", "root-b"}},
	})
	raw, err := evidenceLineRanges(rec).encode()
	testutil.FailErr(t, "marshal rooted record", err)
	if !strings.Contains(raw, `"v":1`) || !strings.Contains(raw, `"path_roots":{"b.txt":["root-a","root-b"]}`) {
		t.Fatalf("rooted record payload = %s, want v=1 with path_roots", raw)
	}
	var decoded evidence.Record
	testutil.FailErr(t, "unmarshal rooted record", unmarshalEvidenceLineRanges(raw, &decoded))
	if got := evidence.CloneRecordForStore(decoded).PathRoots; len(got) != 1 || !slices.Equal(got["b.txt"], []string{"root-a", "root-b"}) {
		t.Fatalf("decoded path roots = %v, want b.txt in root-a and root-b", got)
	}
}
