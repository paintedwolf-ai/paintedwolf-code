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

func TestEvidencePathUsesPlainSlotIDAndReadsLegacyPrefixedDir(t *testing.T) {
	if got := EvidencePath(DefaultEvidenceDir, "", "scan:scan-123", evidence.GateTypeSecurity); got != "evidence/scan-123/security.jsonl" {
		t.Fatalf("EvidencePath(empty run) = %q, want %q", got, "evidence/scan-123/security.jsonl")
	}
	if got := EvidencePath(DefaultEvidenceDir, "dep-1", "scan:scan-123", evidence.GateTypeSecurity); got != "evidence/dep-1/scan-123/security.jsonl" {
		t.Fatalf("EvidencePath(with run) = %q, want %q", got, "evidence/dep-1/scan-123/security.jsonl")
	}

	root := t.TempDir()
	store := NewJSONLStore(DefaultEvidenceDir)
	rec := evidence.Record{GateType: string(evidence.GateTypeSecurity), Slot: "scan:scan-new", GateVerdict: "passed", Summary: "plain dir"}
	testutil.FailErr(t, "append scan evidence", store.Append(t.Context(), root, rec))

	plainPath := filepath.Join(root, "evidence", "scan-new", "security.jsonl")
	if _, err := os.Stat(plainPath); err != nil {
		t.Fatalf("expected plain id evidence file %s: %v", plainPath, err)
	}
	legacyNewPath := filepath.Join(root, "evidence", "scan:scan-new", "security.jsonl")
	if _, err := os.Stat(legacyNewPath); !os.IsNotExist(err) {
		t.Fatalf("unexpected colon folder %s: err=%v", legacyNewPath, err)
	}
	got, err := store.ReadAll(t.Context(), root, "", "scan:scan-new", evidence.GateTypeSecurity)
	testutil.FailErr(t, "read plain scan evidence", err)
	if len(got) != 1 || got[0].Slot != "scan:scan-new" || got[0].Summary != "plain dir" {
		t.Fatalf("plain records = %+v", got)
	}

	if legacyRel, ok := legacyEvidencePath(DefaultEvidenceDir, "", "scan:scan-old", evidence.GateTypeSecurity); ok {
		legacyPath := filepath.Join(root, legacyRel)
		testutil.FailErr(t, "mkdir legacy dir", os.MkdirAll(filepath.Dir(legacyPath), 0o700))
		raw := `{"type":"security","slot":"scan:scan-old","run_id":"","verdict":"passed","summary":"legacy dir"}` + "\n"
		testutil.FailErr(t, "write legacy file", os.WriteFile(legacyPath, []byte(raw), 0o600))
		legacyGot, err := store.ReadAll(t.Context(), root, "", "scan:scan-old", evidence.GateTypeSecurity)
		testutil.FailErr(t, "read legacy scan evidence", err)
		if len(legacyGot) != 1 || legacyGot[0].Summary != "legacy dir" {
			t.Fatalf("legacy records = %+v", legacyGot)
		}
	}
}
