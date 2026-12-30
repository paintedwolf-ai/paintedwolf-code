package graph

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type stubHistoryView struct {
	*langFixture
	baseFn func(context.Context) (View, error)
}

func (v *stubHistoryView) Base(ctx context.Context, _ Reads) (View, error) {
	return v.baseFn(ctx)
}

func comparisonReasons(rows [][]any) []string {
	seen := map[string]bool{}
	var out []string
	for _, row := range rows {
		if row[1] == "comparison" {
			reason, _ := row[0].(string)
			if !seen[reason] {
				seen[reason] = true
				out = append(out, reason)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestCompareClassifiesBaseErrorsAndDoesNotCacheFailures(t *testing.T) {
	baseFiles := map[string]struct{ lang, src string }{
		"a.py": {lang: "python", src: "def f(): return 1\n"},
	}
	liveFiles := map[string]struct{ lang, src string }{
		"a.py": {lang: "python", src: "def f(): return 2\n"},
	}
	newWorkingBase := func(id Identity) View {
		v := newLangFixture(baseFiles)
		v.allowFiles = true
		v.id = id
		v.id.SnapshotID = "base-snap"
		return v
	}

	newPair := func(baseFn func(context.Context, Identity) (View, error)) (*Source, *stubHistoryView) {
		live := newLangFixture(liveFiles)
		live.allowFiles = true
		h := &stubHistoryView{langFixture: live}
		h.baseFn = func(ctx context.Context) (View, error) {
			return baseFn(ctx, live.id)
		}
		cache := NewCacheWithBudget(nil)
		t.Cleanup(func() { _ = cache.Close() })
		src := NewSourceWithBudget(cache, h, declParser{}, cache.memory.external)
		t.Cleanup(func() { _ = src.Close() })
		return src, h
	}

	assertFullRetry := func(t *testing.T, src *Source, h *stubHistoryView) {
		t.Helper()
		h.baseFn = func(_ context.Context) (View, error) {
			return newWorkingBase(h.id), nil
		}
		snap, err := src.Load(t.Context(), []string{"changes", "comparison"})
		if err != nil {
			t.Fatalf("retry Load(changes): %v", err)
		}
		for _, reason := range comparisonReasons(snap.Tables["diagnostics"]) {
			if slices.Contains([]string{"history_unavailable", "history_withheld", "resource_limit", "history_read_failed"}, reason) {
				t.Fatalf("retry diagnostics still reported base failure %q: %v", reason, snap.Tables["diagnostics"])
			}
		}
		if len(snap.Tables["comparison"]) != 1 || snap.Tables["comparison"][0][0] != "base-snap" {
			t.Fatalf("retry comparison = %v, want base-snap row", snap.Tables["comparison"])
		}
		if len(snap.Tables["changes"]) != 1 || snap.Tables["changes"][0][1] != "modified" || snap.Tables["changes"][0][2] != "a.f" {
			t.Fatalf("retry changes = %v, want single modified a.f", snap.Tables["changes"])
		}
	}

	for _, tc := range []struct {
		name       string
		baseErr    error
		wantReason string
	}{
		{name: "no_earlier_state", baseErr: ErrNoHistory, wantReason: "history_unavailable"},
		{name: "history_outside_folder", baseErr: ErrHistoryOutsideFolder, wantReason: "history_outside_folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			src, _ := newPair(func(_ context.Context, _ Identity) (View, error) {
				calls++
				return nil, tc.baseErr
			})
			snap, err := src.Load(t.Context(), []string{"changes"})
			if err != nil {
				t.Fatalf("Load(changes): %v", err)
			}
			if got := comparisonReasons(snap.Tables["diagnostics"]); !slices.Equal(got, []string{tc.wantReason}) {
				t.Fatalf("diagnostics = %v, want [%s]", got, tc.wantReason)
			}
			if _, err := src.Load(t.Context(), []string{"changes"}); err != nil {
				t.Fatalf("second Load(changes): %v", err)
			}
			if calls != 1 {
				t.Fatalf("Base calls = %d, want 1 (confirmed %s may be cached)", calls, tc.wantReason)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		baseErr error
		wantErr error
	}{
		{name: "canceled", baseErr: context.Canceled, wantErr: context.Canceled},
		{name: "deadline_exceeded", baseErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
		{name: "revoked", baseErr: ErrRevoked, wantErr: ErrRevoked},
	} {
		t.Run(tc.name+"_returned_and_not_cached", func(t *testing.T) {
			src, h := newPair(func(_ context.Context, _ Identity) (View, error) {
				return nil, tc.baseErr
			})
			if _, err := src.Load(t.Context(), []string{"changes"}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Load(changes) err = %v, want %v", err, tc.wantErr)
			}
			assertFullRetry(t, src, h)
		})
	}

	for _, tc := range []struct {
		name       string
		baseErr    error
		wantReason string
	}{
		{name: "resource_limit", baseErr: ErrLimit, wantReason: "resource_limit"},
		{name: "history_withheld", baseErr: ErrHistoryWithheld, wantReason: "history_withheld"},
		{name: "read_failure", baseErr: errors.New("open .git: permission denied"), wantReason: "history_read_failed"},
		{name: "nil_view", baseErr: nil, wantReason: "history_read_failed"},
	} {
		t.Run(tc.name+"_diagnostic_and_not_cached", func(t *testing.T) {
			src, h := newPair(func(_ context.Context, _ Identity) (View, error) {
				return nil, tc.baseErr
			})
			snap, err := src.Load(t.Context(), []string{"changes"})
			if err != nil {
				t.Fatalf("Load(changes): %v", err)
			}
			if got := comparisonReasons(snap.Tables["diagnostics"]); !slices.Equal(got, []string{tc.wantReason}) {
				t.Fatalf("diagnostics = %v, want [%s]", got, tc.wantReason)
			}
			for _, row := range snap.Tables["coverage"] {
				if slices.Contains(historical, row[1].(string)) && row[2] != int64(0) {
					t.Fatalf("coverage for %s = %v, want 0", row[1], row[2])
				}
			}
			assertFullRetry(t, src, h)
		})
	}
}
