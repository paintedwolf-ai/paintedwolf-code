package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

func TestOnlyAStatedCauseRefusesAPreparation(t *testing.T) {
	_, _, layout := NewManager(t.TempDir(), adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()), Filesystem{}).CreateWorkerBranch(t.Context(), []projectroot.RootRef{{ID: "root"}}, "root", "job")
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, gaveUp := AcquireBranchPreparation(ended, "job")

	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"no usable layout":           {layout, true},
		"no room":                    {&adapter.WorkspaceCapacityError{Required: 2, Available: 1}, true},
		"no place":                   {workerplacement.ErrNoLocationOutsideRoots, true},
		"no adapter":                 {&adapter.AdapterError{Op: "choose", ReasonCode: adapter.ReasonUnsupportedPlatform, Cause: adapter.ErrRefused}, true},
		"checkpoint gone":            {fmt.Errorf("%w: %w", recovery.ErrIncompleteCheckpoint, fs.ErrNotExist), true},
		"object gone":                {recovery.ErrMissingRetainedObject, true},
		"checkpoint unread":          {fmt.Errorf("%w: %w", recovery.ErrParentCheckpointNotFound, recovery.ErrCheckpointUnread), false},
		"checkpoint without a cause": {fmt.Errorf("%w: %w", recovery.ErrIncompleteCheckpoint, fs.ErrPermission), false},
		"adapter that failed":        {&adapter.AdapterError{Op: "prepare", ReasonCode: adapter.ReasonMountDenied, Cause: fs.ErrPermission}, false},
		"adapter without a cause":    {&adapter.AdapterError{Op: "prepare", ReasonCode: adapter.ReasonUnsupportedPlatform}, false},
		"caller that gave up":        {gaveUp, false},
		"caller out of time":         {context.DeadlineExceeded, false},
	} {
		if c.err == nil {
			t.Fatalf("%s: no error", name)
		}
		if got := PreparationRefused(errors.Join(c.err)); got != c.want {
			t.Errorf("%s: refused=%v for %v", name, got, c.err)
		}
	}
}
