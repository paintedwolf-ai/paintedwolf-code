package scan

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func makeSyntheticLedgerEntries(start, count int) []api.FindingLedgerEntry {
	entries := make([]api.FindingLedgerEntry, count)
	for i := range count {
		idx := start + i
		entries[i] = api.FindingLedgerEntry{
			Finding: api.SecurityFinding{
				RuleID: fmt.Sprintf("rule-%05d", idx),
				Level:  api.FindingLevelHigh,
				Fingerprints: api.SecurityFindingFingerprints{
					Primary: fmt.Sprintf("fp-%05d", idx),
				},
			},
			State:     api.FindingLedgerOpen,
			ScannerID: "sast-a",
		}
	}
	return entries
}

func TestCollectLedgerExportPagesPreventsRepeatedCursorLoops(t *testing.T) {
	t.Run("immediate repeated cursor", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, cursor string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			if calls > 5 {
				t.Fatal("loop did not terminate on repeated cursor")
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 2),
				TotalMatch: 10,
				NextCursor: "cursor-stuck",
			}, nil
		})
		if err == nil {
			t.Fatal("expected repeated cursor error, got nil")
		}
		if calls != 2 {
			t.Fatalf("fetch calls = %d, want 2 (first page + repeated cursor detection)", calls)
		}
	})

	t.Run("revisited earlier cursor", func(t *testing.T) {
		cursors := []string{"c1", "c2", "c1"}
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			idx := calls
			calls++
			if idx >= len(cursors) {
				t.Fatal("loop did not terminate on revisited cursor")
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(idx*2, 2),
				TotalMatch: 10,
				NextCursor: cursors[idx],
			}, nil
		})
		if err == nil {
			t.Fatal("expected revisited cursor error, got nil")
		}
		if calls != 3 {
			t.Fatalf("fetch calls = %d, want 3", calls)
		}
	})

	t.Run("empty page with non-empty next cursor", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{
				Entries:    nil,
				TotalMatch: 5,
				NextCursor: fmt.Sprintf("c-%d", calls),
			}, nil
		})
		if err == nil {
			t.Fatal("expected non-advancing cursor error, got nil")
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1", calls)
		}
	})
}

func TestCollectLedgerExportPagesPreservesCancellation(t *testing.T) {
	t.Run("canceled before first page", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		_, err := collectLedgerExportPages(ctx, 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{TotalMatch: 0}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 0 {
			t.Fatalf("fetch calls = %d, want 0", calls)
		}
	})

	t.Run("canceled mid-pagination", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		_, err := collectLedgerExportPages(ctx, 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			cancel()
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 2),
				TotalMatch: 4,
				NextCursor: "page-2",
			}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1", calls)
		}
	})
}

func TestCollectLedgerExportPagesEnforcesCeilingAndCountConsistency(t *testing.T) {
	t.Run("exceeds ceiling on first page total_match", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 5000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 500),
				TotalMatch: 5001,
				NextCursor: "page-2",
			}, nil
		})
		var limitErr *LedgerExportLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("err = %v, want *LedgerExportLimitError", err)
		}
		if limitErr.TotalMatch != 5001 || limitErr.Limit != 5000 {
			t.Fatalf("limitErr = %+v, want TotalMatch=5001 Limit=5000", limitErr)
		}
		if calls != 1 {
			t.Fatalf("fetch calls = %d, want 1 (fail before fetching further pages)", calls)
		}
	})

	t.Run("fails closed when collected count disagrees with total_match", func(t *testing.T) {
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(0, 3),
				TotalMatch: 5,
				NextCursor: "",
			}, nil
		})
		if err == nil {
			t.Fatal("expected count mismatch error, got nil")
		}
	})

	t.Run("fails closed when total_match changes between pages", func(t *testing.T) {
		calls := 0
		_, err := collectLedgerExportPages(t.Context(), 1000, func(_ context.Context, _ string, _ int) (*api.FindingLedgerResponse, error) {
			calls++
			if calls == 1 {
				return &api.FindingLedgerResponse{
					Entries:    makeSyntheticLedgerEntries(0, 2),
					TotalMatch: 4,
					NextCursor: "page-2",
				}, nil
			}
			return &api.FindingLedgerResponse{
				Entries:    makeSyntheticLedgerEntries(2, 2),
				TotalMatch: 5,
				NextCursor: "",
			}, nil
		})
		if err == nil {
			t.Fatal("expected snapshot drift error, got nil")
		}
	})
}
