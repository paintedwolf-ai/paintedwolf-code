package inspector

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNextCheckMakesEvidenceCutShortByACrashReadable(t *testing.T) {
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
	read := func() ([]string, error) {
		records, err := store.ReadAll(t.Context(), root, "run", "tests", evidence.GateTypeVerify)
		var ids []string
		for _, r := range records {
			ids = append(ids, r.RecordID)
		}
		return ids, err
	}
	for cut := firstEnd; cut < len(whole); cut++ {
		testutil.FailErr(t, "cut evidence", os.WriteFile(path, whole[:cut], 0o600))
		want := []string{"first"}
		switch got, err := read(); {
		case cut == firstEnd || cut == len(whole)-1:
			if cut > firstEnd {
				want = append(want, "second")
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("cut at %d: read %v, %v, want %v", cut, got, err, want)
			}
		case !errors.Is(err, io.ErrUnexpectedEOF):
			t.Fatalf("cut at %d: read %v, %v, want the incomplete record reported", cut, got, err)
		}
		want = append(want, "third")
		testutil.FailErr(t, "write after the cut", store.Append(t.Context(), root, record("third")))
		if got, err := read(); err != nil || !slices.Equal(got, want) {
			t.Fatalf("cut at %d: after the next record read %v, %v, want %v", cut, got, err, want)
		}
	}
}
