package shell

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type copyStaticSource struct{}

func (copyStaticSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "pinned", Tables: map[string][][]any{}}, nil
}
func (copyStaticSource) EditCapabilities(context.Context) ([][]any, error) { return nil, nil }
func (copyStaticSource) Preview(context.Context, relation.Intent) (relation.Preview, error) {
	return relation.Preview{}, nil
}

type copyBudget struct{}

func (copyBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

type copyFixtureBroker struct {
	mu      sync.Mutex
	rootID  string
	recID   string
	dbPath  string
	readers *recordrelations.Readers
	newDB   bool
}

func newCopyFixtureBroker(t *testing.T, rootID, recID string, readers *recordrelations.Readers) *copyFixtureBroker {
	t.Helper()
	return &copyFixtureBroker{
		rootID:  rootID,
		recID:   recID,
		dbPath:  filepath.Join(t.TempDir(), "root.db"),
		readers: readers,
		newDB:   true,
	}
}

func (b *copyFixtureBroker) Open(_ context.Context, operand string, readonly bool) (*Lease, error) {
	if operand == "records.db" {
		return &Lease{
			RootID:        b.recID,
			ReadOnly:      true,
			New:           true,
			Memory:        true,
			Records:       true,
			RecordReaders: b.readers,
			Validate:      func(context.Context) error { return nil },
			Authorize:     func(context.Context, string) error { return nil },
			Close:         func() error { return nil },
		}, nil
	}
	if operand != "root.db" {
		return nil, ErrUnknownName
	}
	b.mu.Lock()
	isNew := b.newDB
	b.mu.Unlock()
	return &Lease{
		RootID:        b.rootID,
		Path:          b.dbPath,
		Source:        copyStaticSource{},
		RecordReaders: b.readers,
		ReadOnly:      readonly,
		New:           isNew,
		Acquire:       func(context.Context) (func(), error) { return func() {}, nil },
		Publish: func(_ context.Context, _ int64, commit func() error) error {
			return commit()
		},
		Initialized: func(context.Context) error {
			b.mu.Lock()
			b.newDB = false
			b.mu.Unlock()
			return nil
		},
		Validate: func(context.Context) error { return nil },
		Authorize: func(_ context.Context, id string) error {
			if id != b.rootID && id != b.recID {
				return errors.New("unauthorized root " + id)
			}
			return nil
		},
		Close: func() error { return nil },
	}, nil
}

func (b *copyFixtureBroker) Guard(_ context.Context, rootIDs []string, fn func() error) error {
	for _, id := range rootIDs {
		if id != b.rootID && id != b.recID {
			return errors.New("unauthorized root " + id)
		}
	}
	return fn()
}

func sd07TestReaders() *recordrelations.Readers {
	msgKind := "chat"
	webSnip := "web observation payload"
	localSnip := "local file snippet"
	scanRoot := "root-A"
	scanPath := "main.go"
	return &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "user", Kind: &msgKind, CreatedAt: "2026-01-01T00:00:00Z", Body: "protected transcript body", RowUntrusted: true},
			}, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "web#1", SessionId: "s1", Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &webSnip, CreatedAt: "2026-01-01T00:00:01Z"},
				{HandleId: "local#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &localSnip, CreatedAt: "2026-01-01T00:00:02Z"},
			}, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: "s1", LineNo: 1, Text: "web body line", RowUntrusted: true},
				}, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: "s1", LineNo: 1, Text: "local body line", RowUntrusted: false},
			}, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "fp1", ScanId: "scan1", Scanner: "gosec", Kind: "sast", RuleId: "G101", Level: "warning", Severity: "medium", SeverityRank: 2, State: "open", RootId: &scanRoot, Path: &scanPath, Summary: "screened finding summary [REDACTED]"},
			}, nil
		},
	}
}

func runSQL(t *testing.T, broker Broker, cs *CopyState, opID, operand string, stmts ...string) (Result, string, error) {
	t.Helper()
	var out, errBuf bytes.Buffer
	args := append([]string{operand}, stmts...)
	res, err := Run(t.Context(), Invocation{
		Args:        args,
		Stdout:      &out,
		Stderr:      &errBuf,
		Broker:      broker,
		Budget:      copyBudget{},
		OperationID: opID,
		CopyState:   cs,
		AdmitWrite:  func(context.Context, Write) error { return nil },
	})
	return res, out.String(), err
}

func TestSD07UntrustedMarkingThroughShell(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())

	// Web-sourced observation body marks invocation output untrusted.
	res, out, err := runSQL(t, broker, nil, "op-u1", "records.db", "SELECT text FROM observation_lines WHERE handle_id='web#1'")
	if err != nil || !res.Untrusted || !strings.Contains(out, "web body line") {
		t.Fatalf("web observation_lines: res=%+v out=%q err=%v", res, out, err)
	}

	// ID-only projection on untrusted observation does NOT mark untrusted.
	res, _, err = runSQL(t, broker, nil, "op-u2", "records.db", "SELECT handle_id FROM observations WHERE handle_id='web#1'")
	if err != nil || res.Untrusted {
		t.Fatalf("id-only projection should not mark untrusted: res=%+v err=%v", res, err)
	}

	// Clean local observation body does NOT mark untrusted.
	res, _, err = runSQL(t, broker, nil, "op-u3", "records.db", "SELECT text FROM observation_lines WHERE handle_id='local#1'")
	if err != nil || res.Untrusted {
		t.Fatalf("local observation_lines should not mark untrusted: res=%+v err=%v", res, err)
	}
}

func TestSD07SavedCopyOneStatementAndIndirectRoutes(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed notes: %v", err)
	}

	cases := []struct {
		name       string
		sql        string
		wantTarget string
	}{
		{
			name:       "insert-select",
			sql:        "ATTACH 'records.db' AS records; INSERT INTO notes SELECT body FROM records.messages",
			wantTarget: "notes",
		},
		{
			name:       "ctas",
			sql:        "ATTACH 'records.db' AS records; CREATE TABLE copied_msgs AS SELECT body FROM records.messages",
			wantTarget: "copied_msgs",
		},
		{
			name:       "insert-returning-from-non-persistable",
			sql:        "ATTACH 'records.db' AS records; INSERT INTO notes VALUES ('x') RETURNING (SELECT body FROM records.messages LIMIT 1)",
			wantTarget: "notes",
		},
		{
			name:       "indirect-cte",
			sql:        "ATTACH 'records.db' AS records; WITH c AS (SELECT body FROM records.messages) INSERT INTO notes SELECT body FROM c",
			wantTarget: "notes",
		},
		{
			name:       "indirect-temp-view",
			sql:        "ATTACH 'records.db' AS records; CREATE TEMP VIEW v AS SELECT body FROM records.messages; INSERT INTO notes SELECT body FROM v",
			wantTarget: "notes",
		},
		{
			name:       "indirect-temp-table",
			sql:        "ATTACH 'records.db' AS records; CREATE TEMP TABLE tmp AS SELECT body FROM records.messages; INSERT INTO notes SELECT body FROM tmp",
			wantTarget: "notes",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := runSQL(t, broker, nil, "copy-"+tc.name+string(rune('0'+i)), "root.db", tc.sql)
			if Kind(err) != RecordsCopyRefused {
				t.Fatalf("kind = %q (%v), want %q", Kind(err), err, RecordsCopyRefused)
			}
			copyErr, ok := RecordsCopy(err)
			if !ok || !slices.Contains(copyErr.Relations, "messages") || copyErr.Target != tc.wantTarget {
				t.Fatalf("RecordsCopy = (%+v, %v), want relation=messages target=%s", copyErr, ok, tc.wantTarget)
			}
		})
	}

	// Verify no rows were inserted and copied_msgs was not created.
	_, out, err := runSQL(t, broker, nil, "verify-empty", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("notes not empty after refused copies: out=%q err=%v", out, err)
	}
	_, out, err = runSQL(t, broker, nil, "verify-no-ctas", "root.db", "SELECT count(*) FROM main.sqlite_schema WHERE name='copied_msgs'")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("CTAS left table behind: out=%q err=%v", out, err)
	}

	// TEMP-only copy succeeds.
	_, out, err = runSQL(t, broker, nil, "temp-only", "root.db", "ATTACH 'records.db' AS records; CREATE TEMP TABLE tmp AS SELECT body FROM records.messages; SELECT count(*) FROM tmp")
	if err != nil || strings.TrimSpace(out) != "1" {
		t.Fatalf("TEMP copy should succeed: out=%q err=%v", out, err)
	}
}

func TestSD07AcrossConnectionsAndPreparedStatements(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Subcase 1: Connection A reads messages, closes A, then Connection B binds fetched value into INSERT.
	t.Run("read-on-A-close-A-insert-on-B", func(t *testing.T) {
		cs := NewCopyState()
		connA, err := OpenReader(t.Context(), Invocation{Args: []string{"records.db"}, Broker: broker, Budget: copyBudget{}, CopyState: cs})
		if err != nil {
			t.Fatalf("open A: %v", err)
		}
		cur, err := connA.Execute("SELECT body FROM messages", Parameters{})
		if err != nil {
			t.Fatalf("exec A: %v", err)
		}
		row, err := cur.Next()
		if err != nil || len(row) != 1 {
			t.Fatalf("fetch A: row=%v err=%v", row, err)
		}
		if !connA.Untrusted() {
			t.Fatal("expected connection A to mark invocation untrusted")
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("close cur A: %v", err)
		}
		if err := connA.Close(); err != nil {
			t.Fatalf("close A: %v", err)
		}

		connB, err := OpenSession(t.Context(), Invocation{
			Args:        []string{"root.db"},
			Broker:      broker,
			Budget:      copyBudget{},
			OperationID: "py-insert-B",
			CopyState:   cs,
			AdmitWrite:  func(context.Context, Write) error { return nil },
		}, false)
		if err != nil {
			t.Fatalf("open B: %v", err)
		}
		defer func() { _ = connB.Close() }()
		_, err = connB.Execute("INSERT INTO notes VALUES (?)", Parameters{Positional: []any{row[0]}})
		if Kind(err) != RecordsCopyRefused {
			t.Fatalf("insert on B after closing A: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
		}
		if !connB.Untrusted() {
			t.Fatal("expected untrusted state to persist across connections in invocation")
		}
	})

	// Subcase 2: Write prepared on B BEFORE read on A, executed AFTER read on A.
	t.Run("prepared-on-B-before-read-on-A", func(t *testing.T) {
		cs := NewCopyState()
		connB, err := OpenSession(t.Context(), Invocation{
			Args:        []string{"root.db"},
			Broker:      broker,
			Budget:      copyBudget{},
			OperationID: "py-prep-B",
			CopyState:   cs,
			AdmitWrite:  func(context.Context, Write) error { return nil },
		}, false)
		if err != nil {
			t.Fatalf("open B: %v", err)
		}
		defer func() { _ = connB.Close() }()
		prep, err := connB.Prepare("INSERT INTO notes VALUES (?)")
		if err != nil {
			t.Fatalf("prepare B: %v", err)
		}

		connA, err := OpenReader(t.Context(), Invocation{Args: []string{"records.db"}, Broker: broker, Budget: copyBudget{}, CopyState: cs})
		if err != nil {
			t.Fatalf("open A: %v", err)
		}
		cur, err := connA.Execute("SELECT body FROM messages", Parameters{})
		if err != nil {
			t.Fatalf("exec A: %v", err)
		}
		row, err := cur.Next()
		if err != nil || len(row) != 1 {
			t.Fatalf("fetch A: row=%v err=%v", row, err)
		}
		_ = cur.Close()
		_ = connA.Close()

		_, err = prep.Execute(Parameters{Positional: []any{row[0]}})
		if Kind(err) != RecordsCopyRefused {
			t.Fatalf("prepared write on B after read on A: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
		}
	})

	_, out, err := runSQL(t, broker, nil, "check-notes-empty", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("notes modified across connections: out=%q err=%v", out, err)
	}
}

func TestSD07DiscardUncommittedWorkAndPreserveCommittedRequests(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cs := NewCopyState()
	// A plan edit committed BEFORE the protected read stands.
	if err := cs.StageRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "early"}}); err != nil {
		t.Fatalf("stage early plan edit: %v", err)
	}
	if err := cs.CommitRequests(); err != nil {
		t.Fatalf("commit early plan edit: %v", err)
	}

	conn, err := OpenSession(t.Context(), Invocation{
		Args:        []string{"root.db"},
		Broker:      broker,
		Budget:      copyBudget{},
		OperationID: "py-discard",
		CopyState:   cs,
		AdmitWrite:  func(context.Context, Write) error { return nil },
	}, false)
	if err != nil {
		t.Fatalf("open conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Begin a transaction, insert into root table, and stage an uncommitted plan edit.
	if _, err := conn.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if _, err := conn.Execute("INSERT INTO notes VALUES ('staged-before-refusal')", Parameters{}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := cs.StageRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "uncommitted"}}); err != nil {
		t.Fatalf("stage uncommitted plan edit: %v", err)
	}

	// Read a non-persistable relation on another connection in the same invocation.
	connRead, err := OpenReader(t.Context(), Invocation{Args: []string{"records.db"}, Broker: broker, Budget: copyBudget{}, CopyState: cs})
	if err != nil {
		t.Fatalf("open records reader: %v", err)
	}
	cur, err := connRead.Execute("SELECT body FROM messages", Parameters{})
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	row, err := cur.Next()
	if err != nil || len(row) != 1 {
		t.Fatalf("fetch message: row=%v err=%v", row, err)
	}
	_ = cur.Close()
	_ = connRead.Close()

	// Attempt a protected copy on conn; refusal must discard both the first insert and the uncommitted plan edit.
	_, err = conn.Execute("INSERT INTO notes VALUES (?)", Parameters{Positional: []any{row[0]}})
	if Kind(err) != RecordsCopyRefused {
		t.Fatalf("protected copy: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
	}

	// Catching the exception and attempting another insert or commit publishes nothing.
	_, err = conn.Execute("INSERT INTO notes VALUES ('after-catch')", Parameters{})
	if Kind(err) != RecordsCopyRefused {
		t.Fatalf("post-refusal insert should be refused: kind=%q err=%v", Kind(err), err)
	}
	_, _ = conn.Execute("COMMIT", Parameters{})
	_ = conn.Close()

	// Root table must be completely unchanged.
	_, out, err := runSQL(t, broker, nil, "verify-discarded", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("uncommitted insert survived refusal: out=%q err=%v", out, err)
	}
	// Earlier committed plan edit stands; uncommitted plan edit was discarded.
	if got := cs.CommittedRequests(); len(got) != 1 || got[0].Payload["label"] != "early" {
		t.Fatalf("CommittedRequests = %+v, want only early committed plan edit", got)
	}
	if got := cs.StagedRequests(); len(got) != 0 {
		t.Fatalf("StagedRequests = %+v, want empty after refusal", got)
	}
}

func TestSD07FindingsAreCopiesAndContentFreeWritesAllowed(t *testing.T) {
	// Findings: summary, body, and ref are each refused after reading messages.
	for _, col := range []string{"summary", "body", "ref"} {
		t.Run("shared_findings-"+col, func(t *testing.T) {
			cs := NewCopyState()
			cs.RecordRead("messages")
			err := cs.CheckHostRequest("shared_findings", []string{col}, nil)
			if Kind(err) != RecordsCopyRefused {
				t.Fatalf("shared_findings.%s: kind=%q err=%v, want %q", col, Kind(err), err, RecordsCopyRefused)
			}
			copyErr, ok := RecordsCopy(err)
			if !ok || copyErr.Target != "shared_findings" || !slices.Contains(copyErr.Relations, "messages") {
				t.Fatalf("copyErr = %+v", copyErr)
			}
		})
	}

	// Content-free writes after reading non-persistable relations are accepted;
	// text columns (plan.label, plan_checks.selector) are refused.
	cs := NewCopyState()
	cs.RecordRead("messages")
	if err := cs.CheckHostRequest("result_acknowledgements", []string{"task_id"}, nil); err != nil {
		t.Fatalf("result_acknowledgements.task_id refused: %v", err)
	}
	if err := cs.CheckHostRequest("plan", []string{"state", "position", "plan_id"}, nil); err != nil {
		t.Fatalf("plan content-free columns refused: %v", err)
	}
	if err := cs.CheckHostRequest("plan_checks", []string{"state", "position", "plan_id", "kind", "artifact_kind", "minimum", "maximum"}, nil); err != nil {
		t.Fatalf("plan_checks content-free columns refused: %v", err)
	}
	if err := cs.CheckHostRequest("plan", []string{"label"}, nil); Kind(err) != RecordsCopyRefused {
		t.Fatalf("plan.label should be refused: %v", err)
	}
}

func TestSD07PersistableCopyLineageReadableByAnotherWorker(t *testing.T) {
	readers := sd07TestReaders()
	brokerActor1 := newCopyFixtureBroker(t, "root-A", "rec-actor-1", readers)

	// Actor 1 copies persistable scan_findings into a root table.
	_, _, err := runSQL(t, brokerActor1, nil, "copy-scans", "root.db",
		"ATTACH 'records.db' AS records; CREATE TABLE saved_scans AS SELECT fingerprint, summary FROM records.scan_findings")
	if err != nil {
		t.Fatalf("persistable copy of scan_findings failed: %v", err)
	}

	// Actor 2 (different per-actor records key, same root-A) reads the copied
	// table and its lineage in howl.investigation_sources.
	brokerActor2 := &copyFixtureBroker{
		rootID:  "root-A",
		recID:   "rec-actor-2",
		dbPath:  brokerActor1.dbPath,
		readers: readers,
		newDB:   false,
	}
	_, rowsOut, err := runSQL(t, brokerActor2, nil, "read-saved", "root.db",
		"SELECT fingerprint, summary FROM saved_scans")
	if err != nil || !strings.Contains(rowsOut, "fp1|screened finding summary [REDACTED]") {
		t.Fatalf("actor 2 read saved_scans: out=%q err=%v", rowsOut, err)
	}
	_, lineageOut, err := runSQL(t, brokerActor2, nil, "read-lineage", "root.db",
		"SELECT object_name, root_id, relation FROM howl.investigation_sources WHERE object_name='saved_scans' AND relation='scan_findings'")
	if err != nil || strings.TrimSpace(lineageOut) != "saved_scans|root-A|scan_findings" {
		t.Fatalf("actor 2 read investigation_sources: out=%q err=%v", lineageOut, err)
	}
}
