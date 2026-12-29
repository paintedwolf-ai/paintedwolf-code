package evidence

import "testing"

func TestLineContentIndexBindsRealHighlightAndSummarizeRecords(t *testing.T) {
	t.Run("read_highlight_records", func(t *testing.T) {
		payload := `{"highlights":[{"path":"internal/db/query.go","line":88,"content":"rows, err := db.Query(fmt.Sprintf(\"SELECT * FROM users WHERE name = '%s'\", input))"}]}`
		recs := ReadHighlightRecords(CitationRoots{}, payload)
		if len(recs) != 1 {
			t.Fatalf("ReadHighlightRecords returned %d records, want 1", len(recs))
		}
		rec := recs[0]
		if !excerptAtCitedLine(rec, "internal/db/query.go", 88, "db.Query(fmt.Sprintf", 0) {
			t.Fatalf("expected highlight record at line 88 to match cited line 88")
		}
		if excerptAtCitedLine(rec, "internal/db/query.go", 89, "db.Query(fmt.Sprintf", 0) {
			t.Fatalf("expected highlight record at line 88 to refuse wrong line 89")
		}
		if excerptAtCitedLine(rec, "internal/db/other.go", 88, "db.Query(fmt.Sprintf", 0) {
			t.Fatalf("expected highlight record for query.go to refuse other.go")
		}
	})

	t.Run("summarize_pack_records_without_transient_grep_lines", func(t *testing.T) {
		payload := `{"pack":{"call_sites":[{"path":"internal/db/query.go","line":88,"excerpt":"rows, err := db.Query(fmt.Sprintf(\"SELECT * FROM users WHERE name = '%s'\", input))"}]}}`
		recs := SummarizePackHighlightRecords(CitationRoots{}, payload)
		if len(recs) != 1 {
			t.Fatalf("SummarizePackHighlightRecords returned %d records, want 1", len(recs))
		}
		rec := recs[0]
		// Simulate persisted/reloaded record where unexported grepLines is nil.
		rec.grepLines = nil
		if !excerptAtCitedLine(rec, "internal/db/query.go", 88, "db.Query(fmt.Sprintf", 0) {
			t.Fatalf("expected summarize highlight record at line 88 to match cited line 88")
		}
		if excerptAtCitedLine(rec, "internal/db/query.go", 87, "db.Query(fmt.Sprintf", 0) {
			t.Fatalf("expected summarize highlight record at line 88 to refuse wrong line 87")
		}
	})

	t.Run("survey_probe_and_mismatched_range_do_not_gain_lines", func(t *testing.T) {
		surveyRec := Record{
			Kind:       "file",
			Shape:      ShapeFileRegion,
			SourceTool: "survey_probe",
			Survey:     true,
			Path:       "internal/db/query.go",
			LineRanges: []LineRange{{Start: 1, End: 1}},
			Body:       []string{"[layout] file bytes=42 ext=.go"},
		}
		if idx := lineContentIndex(surveyRec, "internal/db/query.go"); idx != nil {
			t.Fatalf("survey probe record must not gain indexed lines, got %v", idx)
		}

		mismatchRec := Record{
			Kind:       "file",
			Shape:      ShapeFileRegion,
			SourceTool: "read",
			Survey:     false,
			Path:       "internal/db/query.go",
			LineRanges: []LineRange{{Start: 1, End: 5}},
			Body:       []string{"only one line of text"},
		}
		if idx := lineContentIndex(mismatchRec, "internal/db/query.go"); idx != nil {
			t.Fatalf("record whose LineRanges does not fit its text must not gain indexed lines, got %v", idx)
		}
	})
}
