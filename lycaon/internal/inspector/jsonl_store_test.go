package inspector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvidenceStoreReadsLargeRecordsAndRejectsDamagedTail(t *testing.T) {
	root := t.TempDir()
	store := NewJSONLStore("evidence")
	record := evidence.Record{GateType: "verify", Slot: "tests", RunID: "run", GateVerdict: "passed", Summary: strings.Repeat("x", 128*1024)}
	testutil.FailErr(t, "write evidence", store.Append(t.Context(), root, record))
	records, err := store.ReadAll(t.Context(), root, "run", "tests", evidence.GateTypeVerify)
	testutil.FailErr(t, "read large evidence", err)
	if len(records) != 1 || records[0].Summary != record.Summary {
		t.Fatal("evidence was truncated")
	}
	path := filepath.Join(root, EvidencePath("evidence", "run", "tests", evidence.GateTypeVerify))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	testutil.FailErr(t, "open evidence tail", err)
	_, err = file.WriteString("{broken\n")
	testutil.FailErr(t, "damage evidence tail", err)
	testutil.FailErr(t, "close evidence tail", file.Close())
	if _, err := store.ReadAll(t.Context(), root, "run", "tests", evidence.GateTypeVerify); err == nil {
		t.Fatal("damaged evidence was silently omitted")
	}
}

func TestReadAllTreatsStoredRowWithoutAtAsZeroTime(t *testing.T) {
	root := t.TempDir()
	store := NewJSONLStore("evidence")
	path := filepath.Join(root, EvidencePath("evidence", "run-legacy", "tests", evidence.GateTypeVerify))
	testutil.FailErr(t, "mkdir evidence dir", os.MkdirAll(filepath.Dir(path), 0o700))
	raw := `{"type":"verify","slot":"tests","run_id":"run-legacy","verdict":"passed","summary":"legacy pass"}` + "\n"
	testutil.FailErr(t, "write legacy row", os.WriteFile(path, []byte(raw), 0o600))

	records, err := store.ReadAll(t.Context(), root, "run-legacy", "tests", evidence.GateTypeVerify)
	testutil.FailErr(t, "read legacy row", err)
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	if !records[0].GateAt().IsZero() || records[0].RecordedAt != "" {
		t.Fatalf("stored row without at got timestamp RecordedAt=%q GateAt=%v, want zero time", records[0].RecordedAt, records[0].GateAt())
	}
}

func TestEvidencePathFormat(t *testing.T) {
	for _, tc := range []struct {
		gate evidence.GateType
		want string
	}{
		{evidence.GateTypeVerify, "evidence/dep-1/task-1/verify.jsonl"},
		{evidence.GateTypeReview, "evidence/dep-1/task-1/review.jsonl"},
	} {
		if got := EvidencePath(DefaultEvidenceDir, "dep-1", "task-1", tc.gate); got != tc.want {
			t.Fatalf("EvidencePath(%s) = %q, want %q", tc.gate, got, tc.want)
		}
	}
}
