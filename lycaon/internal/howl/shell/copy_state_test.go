package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type copyStaticSource struct{}

func (copyStaticSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "pinned", Tables: map[string][][]any{
		"coverage": {{"", "files", int64(1), int64(1), int64(0)}},
	}}, nil
}
func (copyStaticSource) EditCapabilities(context.Context) ([][]any, error) { return nil, nil }

type copyBudget struct{}

func (copyBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

type copyFixtureBroker struct {
	mu      sync.Mutex
	rootID  string
	recID   string
	dbPath  string
	readers *recordrelations.Readers
	newDB   bool
	// onAcquire and onPublish run while a session waits to write and to commit.
	onAcquire, onPublish func()
	reach                *recordrelations.Reach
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
			Reach:         b.reach,
			Validate:      func(context.Context) error { return nil },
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
		Reach:         b.reach,
		ReadOnly:      readonly,
		New:           isNew,
		Acquire: func(context.Context) (func(), error) {
			if b.onAcquire != nil {
				b.onAcquire()
			}
			return func() {}, nil
		},
		Publish: func(_ context.Context, _ int64, commit func() error) error {
			if b.onPublish != nil {
				b.onPublish()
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
		Close:    func() error { return nil },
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

func copyTestReaders() *recordrelations.Readers {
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

// runSQL runs statements that the command itself contains.
func runSQL(t *testing.T, broker Broker, cs *CopyState, opID, operand string, stmts ...string) (Result, string, error) {
	t.Helper()
	return runWritten(t, true, broker, cs, opID, operand, stmts...)
}

func runWritten(t *testing.T, writtenOut bool, broker Broker, cs *CopyState, opID, operand string, stmts ...string) (Result, string, error) {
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
		WrittenOut:  writtenOut,
	})
	return res, out.String(), err
}

func TestUntrustedMarkingThroughShell(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())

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

func TestSavedCopyOneStatementAndIndirectRoutes(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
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
			name:       "updated-temp-row",
			sql:        "ATTACH 'records.db' AS records; CREATE TEMP TABLE tmp(body); INSERT INTO tmp VALUES ('x'); UPDATE tmp SET body = (SELECT body FROM records.messages LIMIT 1); INSERT INTO notes SELECT body FROM tmp",
			wantTarget: "notes",
		},
		{
			name:       "temp-table-of-a-temp-table",
			sql:        "ATTACH 'records.db' AS records; CREATE TEMP TABLE a AS SELECT body FROM records.messages; CREATE TEMP TABLE b(body); INSERT INTO b SELECT body FROM a; INSERT INTO notes SELECT body FROM b",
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

// Of a statement that a program put together the host cannot tell whether it
// holds what another connection read. What the command itself says, it can.
func TestAComputedStatementMayHoldWhatAnotherConnectionRead(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cs := NewCopyState()
	conn, err := OpenReader(t.Context(), Invocation{Args: []string{"records.db"}, Broker: broker, Budget: copyBudget{}, CopyState: cs})
	testutil.FailErr(t, "open reader", err)
	cur, err := conn.Execute("SELECT body FROM messages", Parameters{})
	testutil.FailErr(t, "read messages", err)
	row, err := cur.Next()
	if err != nil || len(row) != 1 {
		t.Fatalf("fetch: row=%v err=%v", row, err)
	}
	testutil.FailErr(t, "close cursor", cur.Close())
	testutil.FailErr(t, "close reader", conn.Close())

	_, _, err = runSQL(t, broker, cs, "written", "root.db", "INSERT INTO notes VALUES ('my own words')")
	testutil.FailErr(t, "insert of the command's own text after the read", err)
	if _, _, err := runWritten(t, false, broker, cs, "computed", "root.db", "INSERT INTO notes VALUES ('fetched')"); Kind(err) != RecordsCopyRefused {
		t.Fatalf("insert after the read: kind=%q err=%v, want %q", Kind(err), err, RecordsCopyRefused)
	}
	if refused, _ := cs.Refused(); !refused.Unseen {
		t.Fatalf("refusal %+v does not say that its values were not seen", refused)
	}
	if !cs.Untrusted() {
		t.Fatal("the invocation lost the mark of the untrusted row it read")
	}
	_, out, err := runSQL(t, broker, nil, "check", "root.db", "SELECT val FROM notes")
	if err != nil || out != "my own words\n" {
		t.Fatalf("notes: out=%q err=%v, want only the command's own text", out, err)
	}
}

func TestARefusedCopyDiscardsTheOpenTransaction(t *testing.T) {
	broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE notes(val TEXT)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cs := NewCopyState()
	for _, sql := range []string{
		attachRecords + "BEGIN; INSERT INTO notes VALUES ('before'); INSERT INTO notes SELECT body FROM records.messages; COMMIT",
		"INSERT INTO notes VALUES ('after')",
	} {
		if _, _, err := runSQL(t, broker, cs, "refused", "root.db", sql); Kind(err) != RecordsCopyRefused {
			t.Fatalf("%s: kind=%q err=%v, want %q", sql, Kind(err), err, RecordsCopyRefused)
		}
	}
	_, out, err := runSQL(t, broker, nil, "check", "root.db", "SELECT count(*) FROM notes")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Fatalf("a row survived the refusal: out=%q err=%v", out, err)
	}
}

func TestPersistableCopyLineageReadableByAnotherWorker(t *testing.T) {
	readers := copyTestReaders()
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
			_, cnt, cntErr := runSQL(t, broker, nil, fmt.Sprintf("cat-cnt-ok-%d", i), "root.db", "SELECT count(*) FROM notes")
			if cntErr != nil || strings.TrimSpace(cnt) == "0" || strings.TrimSpace(cnt) == "" {
				t.Errorf("%s (persistable=true) saved 0 rows in notes: out=%q err=%v", name, cnt, cntErr)
			}
			_, _, _ = runSQL(t, broker, nil, fmt.Sprintf("cat-clr-%d", i), "root.db", "DELETE FROM notes")
		}
	}
}
