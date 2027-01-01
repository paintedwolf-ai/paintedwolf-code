package checkpoint

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func largeBody(t *testing.T) []byte {
	t.Helper()
	body := make([]byte, 2*MaxMergeBytes)
	_, err := rand.Read(body)
	testutil.FailErr(t, "random content", err)
	return body
}

// Planning, landing and taking back a large file never hold it in memory. The test measures all
// allocations of the process, so it must not run beside others.
func TestALargeFileIsNeverHeld(t *testing.T) {
	primary := t.TempDir()
	file := filepath.Join(primary, "film.bin")
	before, after := largeBody(t), largeBody(t)
	testutil.FailErr(t, "seed", os.WriteFile(file, before, 0o640))
	promoter, _ := previewAfterLinking(t, primary, []workerEdit{{"film.bin", string(after)}}, func() {})
	holds := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(file)
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, want) {
			t.Fatal("the project holds other content")
		}
	}
	measure := func(step string, run func()) {
		t.Helper()
		var start, end runtime.MemStats
		runtime.ReadMemStats(&start)
		run()
		runtime.ReadMemStats(&end)
		if used := end.TotalAlloc - start.TotalAlloc; used >= uint64(len(after)) {
			t.Errorf("%s allocated %d bytes for a file of %d", step, used, len(after))
		}
	}
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "large"})
	testutil.FailErr(t, "begin", err)
	measure("landing", func() {
		preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked"})
		testutil.FailErr(t, "preview", err)
		_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
		testutil.FailErr(t, "apply", err)
	})
	holds(after)
	measure("taking back", func() { testutil.FailErr(t, "roll back", txn.Rollback(t.Context())) })
	holds(before)
}

func TestLargeFilesThatBothSidesChangedConflict(t *testing.T) {
	primary := t.TempDir()
	file := filepath.Join(primary, "film.bin")
	testutil.FailErr(t, "seed", os.WriteFile(file, largeBody(t), 0o640))
	_, preview := previewAfterLinking(t, primary, []workerEdit{{"film.bin", string(largeBody(t))}}, func() {
		testutil.FailErr(t, "project edit", os.WriteFile(file, largeBody(t), 0o640))
	})
	if len(preview.Conflicts) != 1 || preview.Conflicts[0].Cause != CauseBothChanged {
		t.Fatalf("conflicts = %+v, want both sides changed", preview.Conflicts)
	}
}

func TestContentThatChangedAfterPlanningDoesNotLand(t *testing.T) {
	primary, worker := t.TempDir(), t.TempDir()
	target, source := filepath.Join(primary, "film.bin"), filepath.Join(worker, "film.bin")
	testutil.FailErr(t, "seed project", os.WriteFile(target, []byte("project"), 0o640))
	body := largeBody(t)
	testutil.FailErr(t, "seed worker", os.WriteFile(source, body, 0o640))
	content, _, err := ReadContent(bytes.NewReader(body), int64(len(body)), ContentSource{Root: worker, Rel: "film.bin"})
	testutil.FailErr(t, "read content", err)
	change := PlannedChange{Path: inPrimary("film.bin"), Action: ActionWriteRegular, Mode: 0o640}
	change.SetContent(content)
	testutil.FailErr(t, "later worker edit", os.WriteFile(source, body[1:], 0o640))

	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "changed"})
	testutil.FailErr(t, "begin", err)
	if err := txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{change}, nil); !errors.Is(err, ErrCorruptBlob) {
		t.Fatalf("landing changed content: %v", err)
	}
	got, err := os.ReadFile(target)
	testutil.FailErr(t, "read project", err)
	if string(got) != "project" {
		t.Fatalf("the project holds %d other bytes", len(got))
	}
}
