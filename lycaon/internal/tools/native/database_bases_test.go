package native

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// An approval ends only when its file was read and differs. Whatever else
// stops a proposed change leaves it open, with a reason of its own.
func TestProposalEndsOnlyWhenItsFileWasReadAndDiffers(t *testing.T) {
	conflict := func(data map[string]any) error {
		return &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: data}
	}
	oversized := &toolrejection.ToolReject{Code: policycode.EditFileTooLarge}
	locked := filepath.Join(t.TempDir(), "locked.go")
	testutil.FailErr(t, "write a read-only file", os.WriteFile(locked, nil, 0o400))
	refused := &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid}
	for name, tc := range map[string]struct {
		cause error
		// destination and publication are what the read and the publishing
		// step answer. A source reason stands for its SourceError.
		destination, publication any
	}{
		"nothing failed":             {cause: nil},
		"revision differs":           {&ExecutionRevisionConflict{Path: "a.go"}, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"revision could not be read": {&ExecutionRevisionConflict{Path: "a.go", Cause: io.ErrUnexpectedEOF}, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"file is gone":               {&ExecutionRevisionConflict{Path: "a.go", Cause: fs.ErrNotExist}, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"file may not be read":       {&ExecutionRevisionConflict{Path: "a.go", Cause: fs.ErrPermission}, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"text base differs":          {conflict(map[string]any{"text_base_changed": true}), workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"text base was not read":     {conflict(nil), workspace.ErrUnreadable, workspace.ErrUnreadable},
		"document moved":             {tools.ErrEditorDocumentMoved, workspace.ErrSourceChanged, workspace.ErrSourceChanged},
		"file is read-only":          {rejectReadOnlyDestination(projectpaths.Resolved{Abs: locked}), relation.ReasonDestinationReadOnly, relation.ReasonDestinationReadOnly},
		"file is too large":          {oversized, relation.ReasonDestinationTooLarge, relation.ReasonDestinationTooLarge},
		"chat may not write there":   {refused, nil, relation.ReasonDestinationScope},
		"disk failure":               {io.ErrUnexpectedEOF, workspace.ErrUnreadable, workspace.ErrUnreadable},
		"answer with a meaning":      {workspace.ErrBusy, workspace.ErrBusy, workspace.ErrBusy},
	} {
		check := func(step string, got error, want any) {
			t.Helper()
			var source *workspace.SourceError
			switch want := want.(type) {
			case relation.ReviewReason:
				if !errors.As(got, &source) || source.Reason != want {
					t.Errorf("%s, %s: %v, want %s", name, step, got, want)
				}
			case error:
				if !errors.Is(got, want) || errors.As(got, &source) {
					t.Errorf("%s, %s: %v, want %v", name, step, got, want)
				}
			}
		}
		if tc.cause == nil {
			if destinationFailure(nil) != nil || publicationFailure(nil) != nil {
				t.Errorf("%s: a failure was reported", name)
			}
			continue
		}
		check("read", destinationFailure(tc.cause), tc.destination)
		check("publication", publicationFailure(tc.cause), tc.publication)
	}
}

// A decision about a path is a refusal; a failure to reach one is a failed read.
func TestPathDecisionIsNotAFailedRead(t *testing.T) {
	for _, decision := range []error{
		&toolrejection.ToolReject{Code: policycode.CommandOperandInvalid},
		&projectpaths.PathError{Code: policycode.CommandOperandInvalid, Operand: "a.go", Cause: errors.New("outside")},
	} {
		var source *workspace.SourceError
		if err := refusedOr(decision, relation.ReasonDestinationUnavailable); !errors.As(err, &source) || source.Reason != relation.ReasonDestinationUnavailable {
			t.Errorf("decision %v = %v", decision, err)
		}
	}
	if err := refusedOr(io.ErrUnexpectedEOF, relation.ReasonDestinationUnavailable); shell.Kind(err) != shell.Unreadable {
		t.Errorf("failed read = %v", err)
	}
	if err := refusedOr(context.Canceled, relation.ReasonDestinationUnavailable); !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation = %v", err)
	}
}

// A path that names no file of the database's folder is refused before
// anything is read.
func TestProposalReadsOnlyFilesOfItsFolder(t *testing.T) {
	for _, path := range []string{"", ".", "../a.go", "/a.go", `dir\a.go`, "a.go"} {
		_, err := ExecutionRevisions{}.DatabaseBases(t.Context(), tools.ToolContext{}, workspace.Entry{}, relation.Preview{Hunks: []relation.Hunk{{Path: path}}})
		var source *workspace.SourceError
		if !errors.As(err, &source) || source.Reason != relation.ReasonDestinationUnavailable {
			t.Errorf("%q: %v", path, err)
		}
	}
}
