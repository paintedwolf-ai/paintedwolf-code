package recordsql

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func fakeUntrustedReaders(t *testing.T, untrusted bool) *recordrelations.Readers {
	t.Helper()
	fieldStr := fakeFieldString(t)
	readers := &recordrelations.Readers{
		FileTextShown: func(context.Context, recordrelations.FileText) error { return nil },
	}
	v := reflect.ValueOf(readers).Elem()
	for _, rel := range catalogRelations(t) {
		field := v.FieldByName(goName(string(rel.Name)))
		if !field.IsValid() {
			t.Fatalf("no reader slot for %s", rel.Name)
		}
		relName := rel.Name
		hasFileText := len(rel.FileText) > 0
		rowType := field.Type().Out(0).Elem()
		field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
			if hasFileText {
				args[1].Interface().(recordrelations.Request).ShowsFileText(recordrelations.FileText{RootID: "r1", Path: "a.go", Text: "x"})
			}
			row := reflect.New(rowType).Elem()
			for i := range row.NumField() {
				sf := rowType.Field(i)
				f := row.Field(i)
				target := f
				if f.Kind() == reflect.Pointer {
					f.Set(reflect.New(f.Type().Elem()))
					target = f.Elem()
				}
				switch {
				case sf.Name == "RowUntrusted" && target.Kind() == reflect.Bool:
					target.SetBool(untrusted)
				case sf.Name == "Untrusted" && target.Kind() == reflect.Int64:
					if untrusted {
						target.SetInt(1)
					} else {
						target.SetInt(0)
					}
				case target.Kind() == reflect.String:
					target.SetString(fieldStr(relName, sf.Name))
				case target.Kind() == reflect.Bool:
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

func whereClauseForRequires(t *testing.T, rel recordrelations.Relation) string {
	t.Helper()
	if len(rel.Requires) == 0 {
		return ""
	}
	readersType := reflect.TypeOf(recordrelations.Readers{})
	rf, ok := readersType.FieldByName(goName(string(rel.Name)))
	if !ok {
		t.Fatalf("no reader field for %s", rel.Name)
	}
	rowType := rf.Type.Out(0).Elem()
	parts := make([]string, 0, len(rel.Requires))
	for _, req := range rel.Requires {
		lit := "'x'"
		if sf, ok := rowType.FieldByName(goName(req.Column)); ok {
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

func runUntrustedCheck(t *testing.T, m *Module, conn *sql.Conn, query string, readCols map[string]map[string]bool) (int, bool, error) {
	t.Helper()
	m.Begin(t.Context())
	m.SetReadColumns(readCols)
	defer m.End()
	rows, err := conn.QueryContext(t.Context(), query)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return n, false, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return n, false, err
	}
	if err := rows.Close(); err != nil {
		return n, false, err
	}
	return n, m.Untrusted(), nil
}

// TestUntrustedMarkingCatalogInvariant enforces across every relation in
// record-relations.yaml (discovery root: recordrelations.Load) that output is
// marked untrusted if and only if a fetched row is untrusted and at least one
// catalog-declared Untrusted column is in the statement's read set.
func TestUntrustedMarkingCatalogInvariant(t *testing.T) {
	rels := catalogRelations(t)
	if len(rels) == 0 {
		t.Fatal("catalog discovery returned zero relations")
	}
	mUntrusted, connUntrusted := openRecordsWithReaders(t, fakeUntrustedReaders(t, true))
	mClean, connClean := openRecordsWithReaders(t, fakeUntrustedReaders(t, false))

	for _, rel := range rels {
		name := string(rel.Name)
		where := whereClauseForRequires(t, rel)
		baseCols := map[string]bool{}
		for _, req := range rel.Requires {
			baseCols[req.Column] = true
		}

		if len(rel.Untrusted) == 0 {
			if rel.Name == recordrelations.Coverage {
				mUntrusted.recordCoverage("main", []recordrelations.CoverageEntry{{
					Relation: recordrelations.GitCommits,
					Reason:   recordrelations.ReasonShallowHistory,
					Subject:  "x",
					Count:    1,
				}})
			}
			allRead := map[string]bool{}
			for _, c := range rel.Columns {
				allRead[c] = true
			}
			for k := range baseCols {
				allRead[k] = true
			}
			q := fmt.Sprintf("SELECT %s FROM %s%s", rel.Columns[0], name, where)
			n, got, err := runUntrustedCheck(t, mUntrusted, connUntrusted, q, map[string]map[string]bool{name: allRead})
			if err != nil || n == 0 || got {
				t.Errorf("%s (no catalog untrusted cols): rows=%d untrusted=%v err=%v, want rows>=1 untrusted=false", name, n, got, err)
			}
			continue
		}

		uCol := rel.Untrusted[0]
		uRead := map[string]bool{uCol: true}
		for k := range baseCols {
			uRead[k] = true
		}
		qUntrusted := fmt.Sprintf("SELECT %s FROM %s%s", uCol, name, where)
		if n, got, err := runUntrustedCheck(t, mUntrusted, connUntrusted, qUntrusted, map[string]map[string]bool{name: uRead}); err != nil || n == 0 || !got {
			t.Errorf("%s (untrusted row + untrusted col %s): rows=%d untrusted=%v err=%v, want rows>=1 untrusted=true", name, uCol, n, got, err)
		}
		if n, got, err := runUntrustedCheck(t, mClean, connClean, qUntrusted, map[string]map[string]bool{name: uRead}); err != nil || n == 0 || got {
			t.Errorf("%s (clean row + untrusted col %s): rows=%d untrusted=%v err=%v, want rows>=1 untrusted=false", name, uCol, n, got, err)
		}
		for _, c := range rel.Columns {
			if slices.Contains(rel.Untrusted, c) {
				continue
			}
			cRead := map[string]bool{c: true}
			for k := range baseCols {
				cRead[k] = true
			}
			qCleanCol := fmt.Sprintf("SELECT %s FROM %s%s", c, name, where)
			if n, got, err := runUntrustedCheck(t, mUntrusted, connUntrusted, qCleanCol, map[string]map[string]bool{name: cRead}); err != nil || n == 0 || got {
				t.Errorf("%s (untrusted row + clean col %s): rows=%d untrusted=%v err=%v, want rows>=1 untrusted=false", name, c, n, got, err)
			}
			break
		}
	}
}

func TestUntrustedMarkingRequiresUntrustedRowAndReadColumn(t *testing.T) {
	snipWeb := "untrusted web snippet"
	snipLocal := "trusted local snippet"
	readers := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "local#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &snipLocal, CreatedAt: "2026-01-01T00:00:00Z"},
				{HandleId: "web#1", SessionId: "s1", Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &snipWeb, CreatedAt: "2026-01-01T00:00:01Z"},
			}, nil, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: "s1", LineNo: 1, Text: "<html>untrusted</html>", RowUntrusted: true},
				}, nil, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: "s1", LineNo: 1, Text: "package main", RowUntrusted: false},
			}, nil, nil
		},
	}

	m, conn := openRecordsWithReaders(t, readers)

	cases := []struct {
		name          string
		query         string
		readCols      map[string]map[string]bool
		wantUntrusted bool
	}{
		{
			name:          "observations-untrusted-column-read-and-fetched",
			query:         "SELECT snippet FROM observations WHERE handle_id='web#1'",
			readCols:      map[string]map[string]bool{"observations": {"handle_id": true, "snippet": true}},
			wantUntrusted: true,
		},
		{
			name:          "observations-only-trusted-column-in-read-set",
			query:         "SELECT handle_id FROM observations WHERE handle_id='web#1'",
			readCols:      map[string]map[string]bool{"observations": {"handle_id": true}},
			wantUntrusted: false,
		},
		{
			name:          "observations-clean-row-with-untrusted-column-limit-1",
			query:         "SELECT snippet FROM observations LIMIT 1",
			readCols:      map[string]map[string]bool{"observations": {"snippet": true}},
			wantUntrusted: false,
		},
		{
			name:          "observation-lines-web-row-untrusted-flag",
			query:         "SELECT text FROM observation_lines WHERE handle_id='web#1'",
			readCols:      map[string]map[string]bool{"observation_lines": {"handle_id": true, "text": true}},
			wantUntrusted: true,
		},
		{
			name:          "observation-lines-local-row-clean",
			query:         "SELECT text FROM observation_lines WHERE handle_id='local#1'",
			readCols:      map[string]map[string]bool{"observation_lines": {"handle_id": true, "text": true}},
			wantUntrusted: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m.Begin(t.Context())
			m.SetReadColumns(tc.readCols)
			defer m.End()
			rows, err := conn.QueryContext(t.Context(), tc.query)
			if err != nil {
				t.Fatalf("query %q: %v", tc.query, err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var v any
				if err := rows.Scan(&v); err != nil {
					t.Fatalf("scan: %v", err)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows: %v", err)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if got := m.Untrusted(); got != tc.wantUntrusted {
				t.Fatalf("Untrusted() = %v, want %v", got, tc.wantUntrusted)
			}
		})
	}
}
