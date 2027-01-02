package sourcetree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCapturePreparesAgainAfterCapacityRefusal(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		check func(error) bool
	}{
		{
			name:  "presentation budget",
			err:   pagedview.ErrBudget,
			check: func(err error) bool { return errors.Is(err, pagedview.ErrBudget) },
		},
		{
			name:  "storage full",
			err:   syscall.ENOSPC,
			check: pagedview.StorageFull,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
			root := sourcecatalog.Root{ID: "root", Path: t.TempDir()}
			testutil.FailErr(t, "create fixture file", os.WriteFile(filepath.Join(root.Path, "kept.txt"), []byte("source"), 0o600))
			catalog := sourcecatalog.New()
			notified := make(chan struct{}, 8)
			view := New(t.Context(), pagedview.Scope{Person: "person", Project: "project", Workspace: "workspace"}, []Root{{Root: root, Label: "Source"}}, catalog, func() {
				select {
				case notified <- struct{}{}:
				default:
				}
			})
			t.Cleanup(func() { view.Close(); testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

			var blocked atomic.Bool
			blocked.Store(true)
			var attempts atomic.Int32
			view.mu.Lock()
			view.prepareCoverage = func(ctx context.Context) error {
				attempts.Add(1)
				if blocked.Load() {
					return tc.err
				}
				return view.completeCoverage(ctx)
			}
			view.mu.Unlock()

			// First read starts preparation and returns ErrPreparing.
			if _, err := view.Capture(t.Context()); !errors.Is(err, pagedview.ErrPreparing) {
				t.Fatalf("first capture err = %v, want ErrPreparing", err)
			}
			<-notified

			// Reading after refusal reports the missing capacity without looping.
			_, err := view.Capture(t.Context())
			var prepErr *PreparationError
			if !errors.As(err, &prepErr) || !tc.check(err) {
				t.Fatalf("capture after first refusal err = %v, want PreparationError matching %v", err, tc.err)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("preparation attempts after first refusal = %d, want 1", got)
			}

			// Next read while capacity is still full asks once more and reports the same refusal.
			if _, err := view.Capture(t.Context()); !errors.Is(err, pagedview.ErrPreparing) {
				t.Fatalf("retry capture while full err = %v, want ErrPreparing", err)
			}
			<-notified
			_, err = view.Capture(t.Context())
			if !errors.As(err, &prepErr) || !tc.check(err) {
				t.Fatalf("capture after second refusal err = %v, want PreparationError matching %v", err, tc.err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("preparation attempts after second refusal = %d, want 2", got)
			}

			// Once capacity is free, the next read prepares again and succeeds without reopening folders.
			blocked.Store(false)
			presentation := captureForTest(t, view)
			if got := attempts.Load(); got != 3 {
				t.Fatalf("preparation attempts after recovery = %d, want 3", got)
			}
			frame, err := presentation.Frame(t.Context(), FrameRequest{Limit: 10})
			testutil.FailErr(t, "read recovered frame", err)
			if !frame.Extent.Complete || len(frame.Rows) != 2 || frame.Rows[1].Address.Path != "kept.txt" {
				t.Fatalf("recovered frame = %+v", frame)
			}
		})
	}
}

func TestObserveRevisionDoesNotConsumePreparationError(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root := sourcecatalog.Root{ID: "root", Path: t.TempDir()}
	testutil.FailErr(t, "create fixture file", os.WriteFile(filepath.Join(root.Path, "kept.txt"), []byte("source"), 0o600))
	catalog := sourcecatalog.New()
	notified := make(chan struct{}, 8)
	view := New(t.Context(), pagedview.Scope{Person: "person", Project: "project", Workspace: "workspace"}, []Root{{Root: root, Label: "Source"}}, catalog, func() {
		select {
		case notified <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() { view.Close(); testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

	var blocked atomic.Bool
	blocked.Store(true)
	var attempts atomic.Int32
	view.mu.Lock()
	view.prepareCoverage = func(ctx context.Context) error {
		attempts.Add(1)
		if blocked.Load() {
			return pagedview.ErrBudget
		}
		return view.completeCoverage(ctx)
	}
	view.mu.Unlock()

	// Observing before any preparation reports ErrPreparing without starting Prepare.
	if _, _, err := view.ObserveRevision(t.Context()); !errors.Is(err, pagedview.ErrPreparing) {
		t.Fatalf("observe before prepare err = %v, want ErrPreparing", err)
	}
	if got := attempts.Load(); got != 0 {
		t.Fatalf("observe started preparation: attempts = %d, want 0", got)
	}

	<-view.Prepare()
	<-notified

	// Repeated observations report the refusal without consuming it or retrying.
	for i := range 2 {
		_, _, err := view.ObserveRevision(t.Context())
		var prepErr *PreparationError
		if !errors.As(err, &prepErr) || !errors.Is(err, pagedview.ErrBudget) {
			t.Fatalf("observe %d err = %v, want PreparationError wrapping ErrBudget", i+1, err)
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("observe triggered retry: attempts = %d, want 1", got)
	}

	// The reader still receives the refusal once, then retries on the next read.
	_, _, err := view.Revision(t.Context())
	var prepErr *PreparationError
	if !errors.As(err, &prepErr) || !errors.Is(err, pagedview.ErrBudget) {
		t.Fatalf("first revision err = %v, want PreparationError wrapping ErrBudget", err)
	}
	blocked.Store(false)
	presentation := captureForTest(t, view)
	_, extent := presentation.Revision()
	if !extent.Complete || extent.Rows != 2 {
		t.Fatalf("recovered extent = %+v", extent)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts after recovery = %d, want 2", got)
	}
}
