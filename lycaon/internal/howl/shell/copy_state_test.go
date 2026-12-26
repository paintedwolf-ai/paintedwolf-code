package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/pkg/api"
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
	mu          sync.Mutex
	rootID      string
	recID       string
	dbPath      string
	readers     *recordrelations.Readers
	newDB       bool
	failPublish bool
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
			b.mu.Lock()
			fail := b.failPublish
			b.mu.Unlock()
			if fail {
				return errors.New("injected publish failure before commit")
			}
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
	msgKind := api.MessageKindDraft
	webSnip := "web observation payload"
	localSnip := "local file snippet"
	scanRoot := "root-A"
	scanPath := "main.go"
	return &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "user", Kind: &msgKind, CreatedAt: "2026-01-01T00:00:00Z", Body: "protected transcript body", RowUntrusted: true},
			}, nil, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "web#1", SessionId: "s1", Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &webSnip, CreatedAt: "2026-01-01T00:00:01Z"},
				{HandleId: "local#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &localSnip, CreatedAt: "2026-01-01T00:00:02Z"},
			}, nil, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: "s1", LineNo: 1, Text: "web body line", RowUntrusted: true},
				}, nil, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: "s1", LineNo: 1, Text: "local body line", RowUntrusted: false},
			}, nil, nil
		},
		ScanFindings: func(context.Context, recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanFindingsRow{
				{Fingerprint: "fp1", ScanId: "scan1", Scanner: "gosec", Kind: "sast", RuleId: "G101", Level: "warning", Severity: "medium", SeverityRank: 2, State: "open", RootId: &scanRoot, Path: &scanPath, Summary: "leaked token ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"},
			}, nil, nil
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

	var applied []HostRequest
	apply := func(_ context.Context, reqs []HostRequest) error {
		applied = append(applied, reqs...)
		return nil
	}

	cs := NewCopyState()
	conn, err := OpenSession(t.Context(), Invocation{
		Args:          []string{"root.db"},
		Broker:        broker,
		Budget:        copyBudget{},
		OperationID:   "py-discard",
		CopyState:     cs,
		AdmitWrite:    func(context.Context, Write) error { return nil },
		ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// A plan edit committed BEFORE the protected read stands.
	if err := conn.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "early"}}); err != nil {
		t.Fatalf("commit early plan edit: %v", err)
	}

	// Begin a transaction, insert into root table, and stage an uncommitted plan edit.
	if _, err := conn.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if _, err := conn.Execute("INSERT INTO notes VALUES ('staged-before-refusal')", Parameters{}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := conn.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "uncommitted"}}); err != nil {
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
	if len(applied) != 1 || applied[0].Payload["label"] != "early" {
		t.Fatalf("applied requests = %+v, want only early committed plan edit", applied)
	}
}

// TestF25TransactionAndSavepointRequestOwnership proves F25: host request
// ownership and settlement belong to each connection's transaction and
// savepoints, while protected-read and refusal latches span the invocation.
func TestF25TransactionAndSavepointRequestOwnership(t *testing.T) {
	brokerA := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	brokerB := newCopyFixtureBroker(t, "root-B", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, brokerA, nil, "seed-a", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed A: %v", err)
	}
	if _, _, err := runSQL(t, brokerB, nil, "seed-b", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed B: %v", err)
	}

	var mu sync.Mutex
	var applied []string
	var failNext bool
	validate := func(_ context.Context, _ []HostRequest) error {
		mu.Lock()
		defer mu.Unlock()
		if failNext {
			failNext = false
			return errors.New("injected pre-commit validation failure")
		}
		return nil
	}
	apply := func(_ context.Context, reqs []HostRequest) error {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range reqs {
			applied = append(applied, r.Payload["label"].(string))
		}
		return nil
	}

	cs := NewCopyState()
	connA, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: brokerA, Budget: copyBudget{}, OperationID: "f25-A",
		CopyState: cs, AdmitWrite: func(context.Context, Write) error { return nil }, ValidateRequests: validate, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	defer func() { _ = connA.Close() }()

	connB, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: brokerB, Budget: copyBudget{}, OperationID: "f25-B",
		CopyState: cs, AdmitWrite: func(context.Context, Write) error { return nil }, ValidateRequests: validate, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	defer func() { _ = connB.Close() }()

	// 1. Crossed COMMIT on B must NOT promote A's open request.
	if _, err := connA.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("A BEGIN: %v", err)
	}
	if err := connA.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "A1"}}); err != nil {
		t.Fatalf("stage A1: %v", err)
	}
	if _, err := connB.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("B BEGIN: %v", err)
	}
	if err := connB.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "B1"}}); err != nil {
		t.Fatalf("stage B1: %v", err)
	}
	if _, err := connB.Execute("COMMIT", Parameters{}); err != nil {
		t.Fatalf("B COMMIT: %v", err)
	}
	if !slices.Equal(applied, []string{"B1"}) {
		t.Fatalf("after B COMMIT, applied=%v, want [B1] (A1 must remain uncommitted)", applied)
	}

	// 2. Crossed ROLLBACK on B must NOT erase A's open request.
	if _, err := connB.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("B BEGIN 2: %v", err)
	}
	if err := connB.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "B2-rolled-back"}}); err != nil {
		t.Fatalf("stage B2: %v", err)
	}
	if _, err := connB.Execute("ROLLBACK", Parameters{}); err != nil {
		t.Fatalf("B ROLLBACK: %v", err)
	}

	// 3. SAVEPOINT ROLLBACK on A drops inner request S2 while keeping A1.
	if _, err := connA.Execute("SAVEPOINT sp1", Parameters{}); err != nil {
		t.Fatalf("A SAVEPOINT: %v", err)
	}
	if err := connA.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "S2-rolled-back"}}); err != nil {
		t.Fatalf("stage S2: %v", err)
	}
	if _, err := connA.Execute("ROLLBACK TO sp1", Parameters{}); err != nil {
		t.Fatalf("A ROLLBACK TO sp1: %v", err)
	}
	if _, err := connA.Execute("RELEASE sp1", Parameters{}); err != nil {
		t.Fatalf("A RELEASE sp1: %v", err)
	}
	if _, err := connA.Execute("COMMIT", Parameters{}); err != nil {
		t.Fatalf("A COMMIT: %v", err)
	}
	if !slices.Equal(applied, []string{"B1", "A1"}) {
		t.Fatalf("after A COMMIT, applied=%v, want [B1 A1]", applied)
	}

	// 4. ValidateRequests failure aborts commit before SQLite commits and never
	// invokes ApplyRequests.
	if _, err := connA.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("A BEGIN fail: %v", err)
	}
	if _, err := connA.Execute("INSERT INTO notes VALUES ('must-abort')", Parameters{}); err != nil {
		t.Fatalf("A INSERT: %v", err)
	}
	if err := connA.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "A-fail"}}); err != nil {
		t.Fatalf("stage A-fail: %v", err)
	}
	failNext = true
	if _, err := connA.Execute("COMMIT", Parameters{}); err == nil {
		t.Fatal("COMMIT succeeded despite ValidateRequests error")
	}
	_, _ = connA.Execute("ROLLBACK", Parameters{})
	_, out, err := runSQL(t, brokerA, nil, "check-abort", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("aborted commit left rows in notes: out=%q err=%v", out, err)
	}
	if !slices.Equal(applied, []string{"B1", "A1"}) {
		t.Fatalf("failed validation mutated applied=%v", applied)
	}
}

func TestSD07FindingsAreCopiesAndContentFreeWritesAllowed(t *testing.T) {
	minted := func(table, col, id string) bool {
		return id == "minted-task-1" || id == "minted-plan-1"
	}
	// Findings: summary, body, and ref are each refused after reading messages.
	for _, col := range []string{"summary", "body", "ref"} {
		t.Run("shared_findings-"+col, func(t *testing.T) {
			cs := NewCopyState()
			cs.RecordRead("messages")
			err := cs.CheckHostRequest(HostRequest{Table: "shared_findings", Columns: []string{col}, Payload: map[string]any{col: "val"}}, minted, nil)
			if Kind(err) != RecordsCopyRefused {
				t.Fatalf("shared_findings.%s: kind=%q err=%v, want %q", col, Kind(err), err, RecordsCopyRefused)
			}
			copyErr, ok := RecordsCopy(err)
			if !ok || copyErr.Target != "shared_findings" || !slices.Contains(copyErr.Relations, "messages") {
				t.Fatalf("copyErr = %+v", copyErr)
			}
		})
	}

	// F26: enumerate EVERY writable column from the authoritative
	// writableColumnRegistry (no parallel list), verifying valid
	// closed-domain values and genuinely minted IDs are accepted while
	// protected, invalid, unminted, and unknown columns are refused.
	specs := writableColumnRegistry
	if len(specs) == 0 {
		t.Fatal("writableColumnRegistry is empty")
	}
	for _, spec := range specs {
		switch spec.Domain {
		case CopyDomainProtected:
			cs := NewCopyState()
			cs.RecordRead("messages")
			req := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: "protected-text"}}
			if err := cs.CheckHostRequest(req, minted, nil); Kind(err) != RecordsCopyRefused {
				t.Errorf("%s.%s (protected): err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
			}
		case CopyDomainClosedEnum:
			for _, allowed := range spec.Allowed {
				cs := NewCopyState()
				cs.RecordRead("messages")
				req := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: allowed}}
				if err := cs.CheckHostRequest(req, minted, nil); err != nil {
					t.Errorf("%s.%s=%q (closed enum): refused %v", spec.Table, spec.Column, allowed, err)
				}
			}
			cs := NewCopyState()
			cs.RecordRead("messages")
			bad := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: "smuggled-free-text"}}
			if err := cs.CheckHostRequest(bad, minted, nil); Kind(err) != RecordsCopyRefused {
				t.Errorf("%s.%s (invalid enum value): err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
			}
		case CopyDomainInteger:
			cs := NewCopyState()
			cs.RecordRead("messages")
			okReq := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: int64(1)}}
			if err := cs.CheckHostRequest(okReq, minted, nil); err != nil {
				t.Errorf("%s.%s=1 (integer): refused %v", spec.Table, spec.Column, err)
			}
			cs2 := NewCopyState()
			cs2.RecordRead("messages")
			badReq := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: "smuggled-text"}}
			if err := cs2.CheckHostRequest(badReq, minted, nil); Kind(err) != RecordsCopyRefused {
				t.Errorf("%s.%s (non-integer): err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
			}
		case CopyDomainMintedID:
			goodID := "minted-plan-1"
			if spec.Column == "task_id" {
				goodID = "minted-task-1"
			}
			cs := NewCopyState()
			cs.RecordRead("messages")
			okReq := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: goodID}}
			if err := cs.CheckHostRequest(okReq, minted, nil); err != nil {
				t.Errorf("%s.%s (minted ID): refused %v", spec.Table, spec.Column, err)
			}
			csBad := NewCopyState()
			csBad.RecordRead("messages")
			badReq := HostRequest{Table: spec.Table, Columns: []string{spec.Column}, Payload: map[string]any{spec.Column: "forged-secret-id"}}
			if err := csBad.CheckHostRequest(badReq, minted, nil); Kind(err) != RecordsCopyRefused {
				t.Errorf("%s.%s (unminted ID): err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
			}
			csNil := NewCopyState()
			csNil.RecordRead("messages")
			if err := csNil.CheckHostRequest(okReq, nil, nil); Kind(err) != RecordsCopyRefused {
				t.Errorf("%s.%s (nil isMintedID validator): err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
			}
		}
	}

	// Unknown columns and unknown tables default to CopyDomainProtected.
	for _, unknown := range []HostRequest{
		{Table: "plan", Columns: []string{"unknown_col"}, Payload: map[string]any{"unknown_col": "x"}},
		{Table: "unknown_table", Columns: []string{"task_id"}, Payload: map[string]any{"task_id": "minted-task-1"}},
	} {
		cs := NewCopyState()
		cs.RecordRead("messages")
		if err := cs.CheckHostRequest(unknown, minted, nil); Kind(err) != RecordsCopyRefused {
			t.Errorf("unknown %s.%v: err=%v, want RecordsCopyRefused", unknown.Table, unknown.Columns, err)
		}
	}
}

func TestSD07PersistableCopyLineageReadableByAnotherWorker(t *testing.T) {
	readers := sd07TestReaders()
	brokerActor1 := newCopyFixtureBroker(t, "root-A", "rec-actor-1", readers)

	// Actor 1 copies persistable scan_findings into a root table.
	_, _, err := runSQL(t, brokerActor1, nil, "copy-scans", "root.db",
		"CREATE TABLE saved_scans AS SELECT fingerprint, summary FROM scan_findings")
	if err != nil {
		t.Fatalf("persistable copy of scan_findings failed: %v", err)
	}

	// Actor 2 (different per-actor records key, same root-A) reads the copied
	// table and its lineage in catalog.investigation_sources.
	brokerActor2 := &copyFixtureBroker{
		rootID:  "root-A",
		recID:   "rec-actor-2",
		dbPath:  brokerActor1.dbPath,
		readers: readers,
		newDB:   false,
	}
	_, rowsOut, err := runSQL(t, brokerActor2, nil, "read-saved", "root.db",
		"SELECT fingerprint, summary FROM saved_scans")
	if err != nil || !strings.Contains(rowsOut, "fp1|leaked token ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3") {
		t.Fatalf("actor 2 read saved_scans: out=%q err=%v", rowsOut, err)
	}
	_, lineageOut, err := runSQL(t, brokerActor2, nil, "read-lineage", "root.db",
		"SELECT object_name, root_id, relation FROM catalog.investigation_sources WHERE object_name='saved_scans' AND relation='scan_findings'")
	if err != nil || strings.TrimSpace(lineageOut) != "saved_scans|root-A|scan_findings" {
		t.Fatalf("actor 2 read investigation_sources: out=%q err=%v", lineageOut, err)
	}

	// Unchanged authority on readback: an actor without root-A authorization is refused.
	unauthorizedBroker := &copyFixtureBroker{
		rootID:  "root-B",
		recID:   "rec-actor-3",
		dbPath:  brokerActor1.dbPath,
		readers: readers,
		newDB:   false,
	}
	if _, _, err := runSQL(t, unauthorizedBroker, nil, "unauth-read", "root.db", "SELECT fingerprint FROM saved_scans"); err == nil {
		t.Fatal("unauthorized actor without root-A read saved_scans")
	}
}

func copyGoName(snake string) string {
	var b strings.Builder
	for _, part := range strings.Split(snake, "_") {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

func catalogAllFakeReaders(t *testing.T, rels []recordrelations.Relation) *recordrelations.Readers {
	t.Helper()
	allowed := map[string]map[string]string{}
	for _, c := range closedRecordColumns(t) {
		if allowed[c.object.Name] == nil {
			allowed[c.object.Name] = map[string]string{}
		}
		allowed[c.object.Name][copyGoName(c.column.Name)] = c.column.Allowed[0]
	}
	readers := &recordrelations.Readers{}
	v := reflect.ValueOf(readers).Elem()
	for _, rel := range rels {
		field := v.FieldByName(copyGoName(string(rel.Name)))
		if !field.IsValid() {
			t.Fatalf("no reader slot for %s", rel.Name)
		}
		relName := string(rel.Name)
		rowType := field.Type().Out(0).Elem()
		field.Set(reflect.MakeFunc(field.Type(), func([]reflect.Value) []reflect.Value {
			row := reflect.New(rowType).Elem()
			for i := range row.NumField() {
				f := row.Field(i)
				target := f
				if f.Kind() == reflect.Pointer {
					f.Set(reflect.New(f.Type().Elem()))
					target = f.Elem()
				}
				switch target.Kind() {
				case reflect.String:
					val := allowed[relName][rowType.Field(i).Name]
					if val == "" {
						val = "x"
					}
					target.SetString(val)
				case reflect.Bool:
					target.SetBool(false)
				default:
					target.SetInt(1)
				}
			}
			rows := reflect.MakeSlice(field.Type().Out(0), 0, 1)
			return []reflect.Value{reflect.Append(rows, row), reflect.Zero(field.Type().Out(1)), reflect.Zero(field.Type().Out(2))}
		}))
	}
	return readers
}

func catalogWhereRequires(t *testing.T, rel recordrelations.Relation) string {
	t.Helper()
	if len(rel.Requires) == 0 {
		return ""
	}
	readersType := reflect.TypeOf(recordrelations.Readers{})
	rf, ok := readersType.FieldByName(copyGoName(string(rel.Name)))
	if !ok {
		t.Fatalf("no reader field for %s", rel.Name)
	}
	rowType := rf.Type.Out(0).Elem()
	parts := make([]string, 0, len(rel.Requires))
	for _, req := range rel.Requires {
		lit := "'x'"
		if sf, ok := rowType.FieldByName(copyGoName(req.Column)); ok {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() != reflect.String {
				lit = "1"
			}
		}
		parts = append(parts, fmt.Sprintf("%s = %s", req.Column, lit))
	}
	return " WHERE " + strings.Join(parts, " AND ")
}

// TestSavedCopyPersistabilityCatalogInvariant enforces across every relation in
// record-relations.yaml (discovery root: recordrelations.Load) that persistent
// copies into root tables and host-owned text-bearing writes are refused with
// RecordsCopyRefused if and only if the catalog marks Persistable == false.
func TestSavedCopyPersistabilityCatalogInvariant(t *testing.T) {
	cat, err := recordrelations.Load()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	names := cat.Names()
	if len(names) == 0 {
		t.Fatal("catalog discovery returned zero relations")
	}
	rels := make([]recordrelations.Relation, 0, len(names))
	for _, n := range names {
		rel, ok := recordrelations.Lookup(string(n))
		if !ok {
			t.Fatalf("missing compiled relation %s", n)
		}
		rels = append(rels, rel)
	}

	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", catalogAllFakeReaders(t, rels))
	if _, _, err := runSQL(t, broker, nil, "seed-cat", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed notes: %v", err)
	}

	for i, rel := range rels {
		name := string(rel.Name)
		where := catalogWhereRequires(t, rel)
		col := rel.Columns[0]
		var sqlStmt string
		if rel.Database == recordrelations.RootDatabase {
			sqlStmt = fmt.Sprintf("INSERT INTO notes SELECT CAST(%s AS TEXT) FROM %s%s", col, name, where)
		} else {
			sqlStmt = fmt.Sprintf("ATTACH 'records.db' AS records; INSERT INTO notes SELECT CAST(%s AS TEXT) FROM records.%s%s", col, name, where)
		}
		_, _, runErr := runSQL(t, broker, nil, fmt.Sprintf("cat-copy-%d", i), "root.db", sqlStmt)
		if !rel.Persistable {
			if Kind(runErr) != RecordsCopyRefused {
				t.Errorf("%s (persistable=false) SQLite copy: kind=%q err=%v, want %q", name, Kind(runErr), runErr, RecordsCopyRefused)
			} else if copyErr, ok := RecordsCopy(runErr); !ok || copyErr.Target != "notes" || !slices.Contains(copyErr.Relations, name) {
				t.Errorf("%s (persistable=false) RecordsCopy=%+v (ok=%v), want target=notes relation=%s", name, copyErr, ok, name)
			}
			_, cnt, cntErr := runSQL(t, broker, nil, fmt.Sprintf("cat-cnt-%d", i), "root.db", "SELECT count(*) FROM notes")
			if cntErr != nil || strings.TrimSpace(cnt) != "0" {
				t.Errorf("%s (persistable=false) left rows in notes: out=%q err=%v", name, cnt, cntErr)
			}
		} else {
			if runErr != nil {
				t.Errorf("%s (persistable=true) SQLite copy failed: %v", name, runErr)
			}
			_, _, _ = runSQL(t, broker, nil, fmt.Sprintf("cat-clr-%d", i), "root.db", "DELETE FROM notes")
		}

		// Independent host-owned text-bearing write check (shared_findings).
		cs := NewCopyState()
		cs.RecordRead(name)
		hostErr := cs.CheckHostRequest(HostRequest{Table: "shared_findings", Columns: []string{"summary", "body", "ref"}, Payload: map[string]any{"summary": "s", "body": "b", "ref": "r"}}, nil, nil)
		if !rel.Persistable {
			if Kind(hostErr) != RecordsCopyRefused {
				t.Errorf("%s (persistable=false) shared_findings write: kind=%q err=%v, want %q", name, Kind(hostErr), hostErr, RecordsCopyRefused)
			}
		} else if hostErr != nil {
			t.Errorf("%s (persistable=true) shared_findings write refused: %v", name, hostErr)
		}
	}
}

// TestD236HostRequestIdentityAndFreezing verifies 1-to-1 SQLite ASCII fold
// identity, rejection of duplicate folded keys and Unicode lookalikes,
// defensive enum slice cloning, and immutable post-staging request freezing.
func TestD236HostRequestIdentityAndFreezing(t *testing.T) {
	minted := func(_, _, id string) bool { return id == "minted-1" }

	// 1. Duplicate folded keys in payload across every non-protected registry column.
	for _, spec := range writableColumnRegistry {
		var validVal any
		switch spec.Domain {
		case CopyDomainProtected:
			continue
		case CopyDomainClosedEnum:
			validVal = spec.Allowed[0]
		case CopyDomainInteger:
			validVal = int64(1)
		case CopyDomainMintedID:
			validVal = "minted-1"
		}
		cs := NewCopyState()
		cs.RecordRead("messages")
		dup := HostRequest{
			Table:   spec.Table,
			Columns: []string{spec.Column},
			Payload: map[string]any{
				spec.Column:                  validVal,
				strings.ToUpper(spec.Column): "smuggled arbitrary text",
			},
		}
		if err := cs.CheckHostRequest(dup, minted, nil); Kind(err) != RecordsCopyRefused {
			t.Errorf("%s.%s duplicate folded key: err=%v, want RecordsCopyRefused", spec.Table, spec.Column, err)
		}
	}

	// 2. Unicode lookalike identifiers (Kelvin U+212A) must NOT fold to ASCII SQLite names.
	for _, lookalike := range []HostRequest{
		{Table: "plan_chec\u212as", Columns: []string{"state"}, Payload: map[string]any{"state": "passed"}},
		{Table: "result_acknowledgements", Columns: []string{"tas\u212a_id"}, Payload: map[string]any{"tas\u212a_id": "minted-1"}},
	} {
		cs := NewCopyState()
		cs.RecordRead("messages")
		if err := cs.CheckHostRequest(lookalike, minted, nil); Kind(err) != RecordsCopyRefused {
			t.Errorf("unicode lookalike %s.%v: err=%v, want RecordsCopyRefused", lookalike.Table, lookalike.Columns, err)
		}
	}

	// 3. LookupWritableColumn must return a defensive copy of Allowed.
	spec := LookupWritableColumn("plan", "state")
	if len(spec.Allowed) == 0 {
		t.Fatal("plan.state Allowed empty")
	}
	spec.Allowed[0] = "tampered-enum"
	csEnum := NewCopyState()
	csEnum.RecordRead("messages")
	tampered := HostRequest{Table: "plan", Columns: []string{"state"}, Payload: map[string]any{"state": "tampered-enum"}}
	if err := csEnum.CheckHostRequest(tampered, minted, nil); Kind(err) != RecordsCopyRefused {
		t.Fatalf("mutating LookupWritableColumn.Allowed admitted tampered value: err=%v", err)
	}

	// 3b. Unsupported reference types (maps, slices, pointers) must be rejected;
	// owned []byte copies must isolate post-staging caller mutation.
	sVal := "ptr"
	for _, badVal := range []any{map[string]any{"k": "v"}, []string{"a"}, &sVal} {
		if _, ok := freezeHostRequest(HostRequest{
			Table:   "plan",
			Columns: []string{"label"},
			Payload: map[string]any{"label": badVal},
		}); ok {
			t.Errorf("freezeHostRequest unexpectedly accepted reference type %T", badVal)
		}
	}
	blob := []byte("original-blob")
	frozenBlob, ok := freezeHostRequest(HostRequest{
		Table:   "plan",
		Columns: []string{"label"},
		Payload: map[string]any{"label": blob},
	})
	if !ok {
		t.Fatal("freezeHostRequest rejected []byte scalar")
	}
	blob[0] = 'X'
	if string(frozenBlob.Payload["label"].([]byte)) != "original-blob" {
		t.Fatalf("[]byte payload mutated through caller slice: %q", frozenBlob.Payload["label"])
	}

	// 4. Post-staging caller mutation of Columns and Payload must not alter the settled request.
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	var settled []HostRequest
	cs := NewCopyState()
	cs.RecordRead("messages")
	conn, err := OpenSession(t.Context(), Invocation{
		Args:          []string{"root.db"},
		Broker:        broker,
		Budget:        copyBudget{},
		OperationID:   "d236-freeze",
		CopyState:     cs,
		AdmitWrite:    func(context.Context, Write) error { return nil },
		IsMintedID:    minted,
		ApplyRequests: func(_ context.Context, reqs []HostRequest) error { settled = append(settled, reqs...); return nil },
	}, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	cols := []string{"state"}
	payload := map[string]any{"state": "done"}
	if err := conn.StageHostRequest(HostRequest{Table: "plan", Columns: cols, Payload: payload}); err != nil {
		t.Fatalf("stage valid content-free request: %v", err)
	}
	// Caller mutates original slice and map after staging.
	cols[0] = "label"
	payload["state"] = "tampered-after-stage"
	payload["label"] = "leaked-secret"
	if _, err := conn.Execute("COMMIT", Parameters{}); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	if len(settled) != 1 || !slices.Equal(settled[0].Columns, []string{"state"}) || settled[0].Payload["state"] != "done" || len(settled[0].Payload) != 1 {
		t.Fatalf("post-staging mutation leaked into settled request: %+v", settled)
	}
}

// TestD236DurableSettlementBoundary verifies fail-closed settlement without an
// owner, no visible host actions when publication fails between preparation and
// commit or on rollback, preservation of prior commits, and no duplicate
// application on OperationID retry.
func TestD236DurableSettlementBoundary(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed-d236", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1. Fail closed when ApplyRequests owner is nil.
	connNoOwner, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d236-no-owner",
		AdmitWrite: func(context.Context, Write) error { return nil },
	}, false)
	if err != nil {
		t.Fatalf("open no-owner: %v", err)
	}
	if err := connNoOwner.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "orphan"}}); Kind(err) != Admission {
		t.Fatalf("StageHostRequest without owner: kind=%q err=%v, want Admission", Kind(err), err)
	}
	_ = connNoOwner.Close()

	// 2. Prior commit stands; failure between ValidateRequests and SQLite commit
	// (Publish fails) leaves zero visible ApplyRequests calls and zero new rows.
	var applied []string
	var validated int
	apply := func(_ context.Context, reqs []HostRequest) error {
		for _, r := range reqs {
			applied = append(applied, r.Payload["label"].(string))
		}
		return nil
	}
	validate := func(_ context.Context, _ []HostRequest) error {
		validated++
		return nil
	}

	conn1, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d236-op-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ValidateRequests: validate, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open conn1: %v", err)
	}
	if _, err := conn1.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN 1: %v", err)
	}
	if _, err := conn1.Execute("INSERT INTO notes VALUES ('committed-1')", Parameters{}); err != nil {
		t.Fatalf("INSERT 1: %v", err)
	}
	if err := conn1.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "committed-req"}}); err != nil {
		t.Fatalf("stage 1: %v", err)
	}
	if _, err := conn1.Execute("COMMIT", Parameters{}); err != nil {
		t.Fatalf("COMMIT 1: %v", err)
	}
	_ = conn1.Close()
	if !slices.Equal(applied, []string{"committed-req"}) {
		t.Fatalf("after commit 1, applied=%v, want [committed-req]", applied)
	}

	// Failure between ValidateRequests and SQLite commit via broker Publish error.
	conn2, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d236-op-2",
		AdmitWrite: func(context.Context, Write) error { return nil }, ValidateRequests: validate, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open conn2: %v", err)
	}
	if _, err := conn2.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN 2: %v", err)
	}
	if _, err := conn2.Execute("INSERT INTO notes VALUES ('uncommitted-2')", Parameters{}); err != nil {
		t.Fatalf("INSERT 2: %v", err)
	}
	if err := conn2.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "must-not-apply"}}); err != nil {
		t.Fatalf("stage 2: %v", err)
	}
	broker.failPublish = true
	if _, err := conn2.Execute("COMMIT", Parameters{}); err == nil {
		t.Fatal("COMMIT 2 succeeded despite broker Publish error")
	}
	broker.failPublish = false
	_, _ = conn2.Execute("ROLLBACK", Parameters{})
	_ = conn2.Close()

	if validated < 2 {
		t.Fatalf("expected ValidateRequests to run before Publish failure, validated=%d", validated)
	}
	if !slices.Equal(applied, []string{"committed-req"}) {
		t.Fatalf("ApplyRequests ran despite failed SQLite commit: applied=%v", applied)
	}
	_, out, err := runSQL(t, broker, nil, "check-rows-d236", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "1" {
		t.Fatalf("notes count after failed commit = %q (err=%v), want 1", out, err)
	}

	// 3. Retry of already-committed OperationID ("d236-op-1") must not duplicate ApplyRequests.
	connRetry, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d236-op-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ValidateRequests: validate, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open retry: %v", err)
	}
	_, retryErr := connRetry.Execute("INSERT INTO notes VALUES ('retry-dup')", Parameters{})
	if retryErr == nil {
		t.Fatal("retry of committed OperationID unexpectedly succeeded")
	}
	_ = connRetry.Close()
	if !slices.Equal(applied, []string{"committed-req"}) {
		t.Fatalf("retry duplicated ApplyRequests: applied=%v", applied)
	}
}

// TestD248DurableOutboxRecoveryAndIdempotency proves that host requests persist
// in main.howl_outbox inside the committing SQLite transaction with a stable
// deterministic HostRequest.ID:
//  1. Crash between SQLite commit and ApplyRequests survives reopen and drains
//     exactly once (and fails closed if reopened without an ApplyRequests owner).
//  2. Ambiguous acknowledgement (owner applies effect, then returns error before
//     outbox deletion) redelivers the exact same HostRequest.ID on reopen so an
//     idempotent owner applies zero duplicates and clears the outbox.
//  3. Host-only commit retry with the same OperationID never duplicates effects.
func TestD248DurableOutboxRecoveryAndIdempotency(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed-d248", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	seenIDs := map[string]int{}
	appliedLabels := []string{}
	mode := "fail-before-apply"
	ownerApply := func(_ context.Context, reqs []HostRequest) error {
		switch mode {
		case "fail-before-apply":
			return errors.New("simulated crash before delivery")
		case "ambiguous-ack":
			for _, r := range reqs {
				if r.ID == "" {
					t.Errorf("missing deterministic HostRequest.ID on %+v", r)
				}
				seenIDs[r.ID]++
				if seenIDs[r.ID] == 1 {
					appliedLabels = append(appliedLabels, r.Payload["label"].(string))
				}
			}
			return errors.New("simulated crash after apply before ack")
		default:
			for _, r := range reqs {
				if r.ID == "" {
					t.Errorf("missing deterministic HostRequest.ID on %+v", r)
				}
				seenIDs[r.ID]++
				if seenIDs[r.ID] == 1 {
					appliedLabels = append(appliedLabels, r.Payload["label"].(string))
				}
			}
			return nil
		}
	}

	// 1. Host-only transaction commits into SQLite + main.howl_outbox, then
	// fails delivery ("fail-before-apply"), simulating a crash before delivery.
	conn1, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-op-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: ownerApply,
	}, false)
	if err != nil {
		t.Fatalf("open conn1: %v", err)
	}
	if _, err := conn1.Execute("BEGIN", Parameters{}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := conn1.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "survives-crash"}}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := conn1.Execute("COMMIT", Parameters{}); err == nil {
		t.Fatal("expected delivery error on simulated crash")
	}
	_ = conn1.Close()
	if len(appliedLabels) != 0 {
		t.Fatalf("owner applied before delivery succeeded: %v", appliedLabels)
	}

	// Reopening writable without ApplyRequests owner MUST fail closed.
	if cNoOwner, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-no-owner",
		AdmitWrite: func(context.Context, Write) error { return nil },
	}, false); err == nil {
		_ = cNoOwner.Close()
		t.Fatal("writable reopen with pending hostreq outbox succeeded without ApplyRequests owner")
	}

	// 2. Reopen with ambiguous acknowledgement: owner applies once, returns error,
	// so outbox row remains; next reopen delivers the exact same HostRequest.ID,
	// causing zero duplicate effects and clearing the outbox.
	mode = "ambiguous-ack"
	if cAmbig, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-reopen-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: ownerApply,
	}, false); err == nil {
		_ = cAmbig.Close()
		t.Fatal("expected ambiguous-ack reopen to surface delivery error")
	}
	if !slices.Equal(appliedLabels, []string{"survives-crash"}) || len(seenIDs) != 1 {
		t.Fatalf("after ambiguous-ack: labels=%v seenIDs=%v", appliedLabels, seenIDs)
	}

	mode = "ok"
	cRecover, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-reopen-2",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: ownerApply,
	}, false)
	if err != nil {
		t.Fatalf("recovery reopen failed: %v", err)
	}
	_ = cRecover.Close()
	if !slices.Equal(appliedLabels, []string{"survives-crash"}) || len(seenIDs) != 1 {
		t.Fatalf("recovery duplicated or changed HostRequest.ID: labels=%v seenIDs=%v", appliedLabels, seenIDs)
	}
	for id, count := range seenIDs {
		if count != 2 {
			t.Fatalf("expected exactly 2 deliveries (ambiguous + recovery) for stable ID %s, got %d", id, count)
		}
	}

	// 3. Subsequent reopen sees empty outbox (zero extra deliveries).
	cClean, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-reopen-3",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: ownerApply,
	}, false)
	if err != nil {
		t.Fatalf("clean reopen failed: %v", err)
	}
	_ = cClean.Close()
	for id, count := range seenIDs {
		if count != 2 {
			t.Fatalf("outbox not cleared after recovery for %s: count=%d", id, count)
		}
	}

	// 4. Retrying the original host-only OperationID ("d248-op-1") fails with
	// typed *AlreadyCommittedError and does not apply a duplicate request.
	cRetry, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d248-op-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: ownerApply,
	}, false)
	if err != nil {
		t.Fatalf("open retry: %v", err)
	}
	retryErr := cRetry.StageHostRequest(HostRequest{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": "dup-retry"}})
	var already *AlreadyCommittedError
	if !errors.As(retryErr, &already) || already.OperationID != "d248-op-1" {
		t.Fatalf("retried host-only OperationID: err=%v, want *AlreadyCommittedError{OperationID: d248-op-1}", retryErr)
	}
	_ = cRetry.Close()
	if !slices.Equal(appliedLabels, []string{"survives-crash"}) {
		t.Fatalf("retry duplicated owner effect: %v", appliedLabels)
	}
}

// TestD257OutboxScalarRoundTripFidelity verifies exact scalar fidelity across
// freeze, commit into main.howl_outbox, reopen, and delivery: malformed UTF-8
// and NaN/Inf are rejected before validation; non-nil empty []byte{} stays
// distinct from NULL (nil and typed nil []byte); int64, float64, bool, string,
// and binary blobs round-trip losslessly.
func TestD257OutboxScalarRoundTripFidelity(t *testing.T) {
	// 1. Malformed UTF-8 in table, column, key, or text value, and NaN/Inf floats are rejected.
	invalidUTF8 := string([]byte{0xff, 0xfe, 'a'})
	for _, bad := range []HostRequest{
		{Table: invalidUTF8, Columns: []string{"label"}, Payload: map[string]any{"label": "ok"}},
		{Table: "plan", Columns: []string{invalidUTF8}, Payload: map[string]any{invalidUTF8: "ok"}},
		{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": invalidUTF8}},
		{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": math.NaN()}},
		{Table: "plan", Columns: []string{"label"}, Payload: map[string]any{"label": math.Inf(1)}},
	} {
		if _, ok := freezeHostRequest(bad); ok {
			t.Errorf("freezeHostRequest accepted invalid scalar/UTF-8 request: %+v", bad)
		}
	}

	// 2. Commit all admitted scalar kinds into main.howl_outbox, fail initial
	// delivery, reopen, and assert exact lossless round-trip on delivery.
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", sd07TestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed-d257", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var nilBlob []byte
	failFirst := true
	var delivered []HostRequest
	apply := func(_ context.Context, reqs []HostRequest) error {
		if failFirst {
			failFirst = false
			return errors.New("crash before first delivery")
		}
		delivered = append(delivered, reqs...)
		return nil
	}

	conn, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d257-op-1",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantInt := int64((1 << 53) + 7)
	wantBytes := []byte{0x00, 0xff, 0x41}
	req := HostRequest{
		Table:   "plan",
		Columns: []string{"null_col", "typed_nil_blob", "empty_blob", "bin_blob", "text_col", "bool_col", "int_col", "float_col"},
		Payload: map[string]any{
			"null_col":       nil,
			"typed_nil_blob": nilBlob,
			"empty_blob":     []byte{},
			"bin_blob":       wantBytes,
			"text_col":       "valid-utf8-\u2713",
			"bool_col":       true,
			"int_col":        wantInt,
			"float_col":      3.25,
		},
	}
	if err := conn.StageHostRequest(req); err == nil {
		t.Fatal("expected initial delivery error")
	}
	_ = conn.Close()

	reopen, err := OpenSession(t.Context(), Invocation{
		Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: "d257-reopen",
		AdmitWrite: func(context.Context, Write) error { return nil }, ApplyRequests: apply,
	}, false)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	_ = reopen.Close()
	if len(delivered) != 1 {
		t.Fatalf("delivered len=%d, want 1", len(delivered))
	}
	got := delivered[0].Payload
	if got["null_col"] != nil {
		t.Errorf("null_col = %#v, want nil", got["null_col"])
	}
	if got["typed_nil_blob"] != nil {
		t.Errorf("typed_nil_blob = %#v, want nil", got["typed_nil_blob"])
	}
	emptyGot, ok := got["empty_blob"].([]byte)
	if !ok || emptyGot == nil || len(emptyGot) != 0 {
		t.Errorf("empty_blob = %#v (nil=%v), want non-nil empty []byte{}", got["empty_blob"], emptyGot == nil)
	}
	if binGot, ok := got["bin_blob"].([]byte); !ok || !bytes.Equal(binGot, wantBytes) {
		t.Errorf("bin_blob = %#v, want %#v", got["bin_blob"], wantBytes)
	}
	if got["text_col"] != "valid-utf8-\u2713" {
		t.Errorf("text_col = %#v", got["text_col"])
	}
	if got["bool_col"] != true {
		t.Errorf("bool_col = %#v", got["bool_col"])
	}
	if got["int_col"] != wantInt {
		t.Errorf("int_col = %#v (%T), want int64(%d)", got["int_col"], got["int_col"], wantInt)
	}
	if got["float_col"] != 3.25 {
		t.Errorf("float_col = %#v", got["float_col"])
	}
}
