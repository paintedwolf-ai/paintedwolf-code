package recordsql

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestUntrustedMarkingRequiresUntrustedRowAndReadColumn(t *testing.T) {
	snipWeb := "untrusted web snippet"
	snipLocal := "trusted local snippet"
	readers := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "local#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &snipLocal, CreatedAt: "2026-01-01T00:00:00Z"},
				{HandleId: "web#1", SessionId: "s1", Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &snipWeb, CreatedAt: "2026-01-01T00:00:01Z"},
			}, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: "s1", LineNo: 1, Text: "<html>untrusted</html>", RowUntrusted: true},
				}, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: "s1", LineNo: 1, Text: "package main", RowUntrusted: false},
			}, nil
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
