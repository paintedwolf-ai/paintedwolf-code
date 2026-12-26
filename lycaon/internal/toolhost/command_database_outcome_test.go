package toolhost

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestWriteRecordOutcomeNotices(t *testing.T) {
	t.Parallel()

	records := []recordcommits.Record{
		{
			CommitOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusApplied,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/b.go", Changed: true, Outcome: "reserved"},
					{Relation: recordrelations.PathReservations, RowID: "src/a.go", Changed: false, Outcome: "blocked"},
					{Relation: recordrelations.PathReservations, RowID: "src/c.go", Changed: true, Outcome: "reserved_normalized"},
					{Relation: recordrelations.PathReservations, RowID: "", Changed: false, Outcome: "blocked"},
					{Relation: recordrelations.PathReservations, RowID: "src/skip.go", Changed: true, Outcome: ""},
					{Relation: recordrelations.Name("unknown_relation"), RowID: "x", Changed: false, Outcome: "blocked"},
				},
			},
			EndOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusUnchanged,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/d.go", Changed: false, Outcome: "blocked"},
				},
			},
		},
		{
			CommitOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusRefused,
				Rows: []recordcommits.RowResult{
					{Relation: recordrelations.PathReservations, RowID: "src/refused.go", Changed: false, Outcome: "blocked"},
				},
			},
		},
	}

	var buf bytes.Buffer
	if err := writeRecordOutcomeNotices(&buf, records); err != nil {
		t.Fatalf("writeRecordOutcomeNotices: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		"path_reservations src/a.go: held by another worker; not reserved\n",
		"path_reservations src/c.go: stored under normalized path\n",
		"path_reservations: held by another worker; not reserved\n",
		"path_reservations src/d.go: held by another worker; not reserved\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"src/b.go", "src/skip.go", "unknown_relation", "src/refused.go"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("output unexpectedly contained %q:\n%s", unwanted, got)
		}
	}

	wantErr := errors.New("write failed")
	if err := writeRecordOutcomeNotices(failingWriter{err: wantErr}, records[:1]); !errors.Is(err, wantErr) {
		t.Fatalf("write error with RowID = %v, want %v", err, wantErr)
	}
	noRowID := []recordcommits.Record{{
		CommitOutcome: &recordcommits.Outcome{
			Status: recordcommits.StatusUnchanged,
			Rows:   []recordcommits.RowResult{{Relation: recordrelations.PathReservations, Outcome: "blocked"}},
		},
	}}
	if err := writeRecordOutcomeNotices(failingWriter{err: wantErr}, noRowID); !errors.Is(err, wantErr) {
		t.Fatalf("write error without RowID = %v, want %v", err, wantErr)
	}
}
