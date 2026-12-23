package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinkEvidenceBoundedAndFresh(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "databases")
	live := filepath.Join(dir, "current")
	history := filepath.Join(dir, "retired")
	for _, d := range []string{live, history} {
		if err := os.MkdirAll(d, 0700); err != nil {
			testutil.FailErr(t, "mkdir all", err)
		}
	}
	frame := &Frame{area: &Area{directory: NewDirectory(live, nil)}}
	other := filepath.Join(t.TempDir(), "ordinary")
	if err := os.WriteFile(other, []byte("sample"), 0600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	initial, err := os.Lstat(other)
	testutil.FailErr(t, "lstat", err)
	match := func(info os.FileInfo) bool { return os.SameFile(initial, info) }
	if yes, err := frame.ProtectsLink(t.Context(), match); err != nil || yes {
		t.Fatal("unrelated link", yes, err)
	}
	path := filepath.Join(history, "retired.sqlite-journal")
	if err := os.Link(other, path); err != nil {
		testutil.FailErr(t, "link", err)
	}
	if yes, err := frame.ProtectsLink(t.Context(), match); err != nil || !yes {
		t.Fatal("new sidecar missed after previous negative", yes, err)
	}
	if err := os.Remove(path); err != nil {
		testutil.FailErr(t, "remove", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := frame.ProtectsLink(cancelled, match); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation", err)
	}
	frame.linkChecks.Store(LinkEntryLimit - 1)
	for range 3 {
		if _, err := frame.ProtectsLink(t.Context(), match); shell.Kind(err) != shell.BudgetExceeded {
			t.Fatal("partial evidence", err)
		}
		if frame.LinkChecks() != LinkEntryLimit {
			t.Fatalf("exceeded metadata ceiling %d", frame.LinkChecks())
		}
	}
}
