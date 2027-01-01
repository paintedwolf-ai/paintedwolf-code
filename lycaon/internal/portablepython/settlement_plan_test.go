package portablepython

import (
	"context"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// unreadableAside cannot tell whether a temporary name is free.
type unreadableAside struct {
	pythondocuments.DocumentStore
}

func (s unreadableAside) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (pythondocuments.DocumentSnapshot, pythonruntime.Errno) {
	if strings.HasPrefix(path.Base(target.RelPath), ".pw-swap-") {
		return pythondocuments.DocumentSnapshot{Target: target}, pythonruntime.ErrnoEACCES
	}
	return s.DocumentStore.StatDocument(ctx, target)
}

// Changes that cannot be put in order are refused like any others: the program
// is told which files were not saved.
func TestChangesWithoutAnOrderAreNotReportedAsNone(t *testing.T) {
	store := pythondocuments.NewMemoryDocumentStore()
	store.SetSaved("r1", "", "a.txt", []byte("A"), 0o644)
	store.SetSaved("r1", "", "b.txt", []byte("B"), 0o644)
	roots := []pythondocuments.RootSpec{{ID: "r1", Label: "main", Default: true}}
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "swap", Store: unreadableAside{store}, Roots: roots,
	})
	for _, move := range [][2]string{{"a.txt", "t.txt"}, {"b.txt", "a.txt"}, {"t.txt", "b.txt"}} {
		if errno := overlay.Rename(t.Context(), move[0], move[1]); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename %v: %v", move, errno)
		}
	}
	run := &settlement{id: "swap", overlay: overlay}
	_, report, err := run.settle(t.Context(), true)
	if err == nil || report == nil || report.PartialFailure == nil {
		t.Fatalf("lost changes ended as %+v, %v", report, err)
	}
	var dropped []string
	for _, target := range report.Discarded {
		dropped = append(dropped, target.RelPath)
	}
	slices.Sort(dropped)
	if !slices.Equal(dropped, []string{"a.txt", "b.txt"}) {
		t.Errorf("dropped %v, want both files", dropped)
	}
	response := &ToolResponse{Settlement: report}
	stateUnsavedChanges(response, nil, roots)
	want := pythoncatalog.ChangesNotSaved(changedNames(report.Discarded, roots), nil, report.PartialFailure.Error()) + "\n"
	if response.ExitCode != 1 || response.Stderr != want {
		t.Errorf("the program ends with %d and %q, want 1 and %q", response.ExitCode, response.Stderr, want)
	}
}
