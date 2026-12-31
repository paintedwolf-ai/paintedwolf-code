package inspector

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

func TestEvidenceCutShortByACrashLeavesTheOtherRecordsReadable(t *testing.T) {
	root := t.TempDir()
	store := NewJSONLStore("evidence")
	record := func(id string) evidence.Record {
		return evidence.Record{RecordID: id, GateType: "verify", Slot: "tests", RunID: "run", GateVerdict: "passed"}
	}
	path := filepath.Join(root, EvidencePath("evidence", "run", "tests", evidence.GateTypeVerify))
	testutil.FailErr(t, "write first", store.Append(t.Context(), root, record("first")))
	testutil.FailErr(t, "write second", store.Append(t.Context(), root, record("second")))
	whole, err := os.ReadFile(path)
	testutil.FailErr(t, "read evidence", err)
	firstEnd := bytes.IndexByte(whole, '\n') + 1
	ids := func() []string {
		t.Helper()
		records, err := store.ReadAll(t.Context(), root, "run", "tests", evidence.GateTypeVerify)
		testutil.FailErr(t, "read evidence", err)
		var out []string
		for _, r := range records {
			out = append(out, r.RecordID)
		}
		return out
	}
	for cut := firstEnd; cut < len(whole); cut++ {
		testutil.FailErr(t, "cut evidence", os.WriteFile(path, whole[:cut], 0o600))
		want := []string{"first"}
		if cut == len(whole)-1 {
			want = append(want, "second")
		}
		if got := ids(); !slices.Equal(got, want) {
			t.Fatalf("cut at %d: read %v, want %v", cut, got, want)
		}
		testutil.FailErr(t, "write after the cut", store.Append(t.Context(), root, record("third")))
		if got := ids(); !slices.Equal(got, append(want, "third")) {
			t.Fatalf("cut at %d: after the next record read %v, want %v", cut, got, append(want, "third"))
		}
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
