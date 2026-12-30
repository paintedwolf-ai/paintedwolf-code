package app

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// namedFilesStore is the files and folders that a statement's last run read.
const namedFilesStore = "named_files"

// followedPaths follows, for each live subscription on observed_files, the
// paths its last complete run read.
type followedPaths struct {
	// changed runs on the goroutine that reads every notice.
	changed func([]observedStore)

	mu   sync.Mutex
	sets map[string]*pathnotice.Set
}

// begin makes ctx follow what one run of sub reads. The caller reports how the
// run ended.
func (f *followedPaths) begin(ctx context.Context, sub *queryengine.Subscription) (context.Context, func(error)) {
	var parts []observedStore
	for _, input := range sub.Analysis.RevisionInputs {
		if input.Store == namedFilesStore {
			parts = append(parts, observedPart(storeKeyOf(input), sub.Route))
		}
	}
	if len(parts) == 0 {
		return ctx, func(error) {}
	}
	// Keep the last successful set armed until this read can replace it.
	// The hub shares the underlying descriptor for paths in both sets.
	set := pathnotice.New(func(string) {
		if sub.WatchID != "" {
			f.changed(parts)
		}
	})
	ctx = recordrelations.WithFollower(ctx, func(path string) error {
		err := set.Arm(path)
		if errors.Is(err, pathnotice.ErrLimit) {
			return &queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "followed_paths", Message: err.Error()}
		}
		return err
	})
	return ctx, func(err error) {
		if err != nil || sub.WatchID == "" || ctx.Err() != nil {
			set.Close()
			return
		}
		f.mu.Lock()
		old := f.sets[sub.WatchID]
		f.sets[sub.WatchID] = set
		f.mu.Unlock()
		old.Close()
	}
}

// release stops following for every subscription that live refuses.
func (f *followedPaths) release(live func(watchID string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, set := range f.sets {
		if !live(id) {
			set.Close()
			delete(f.sets, id)
		}
	}
}

func storeKeyOf(input sqlshape.RevisionInput) queryengine.StoreKey {
	return queryengine.StoreKey{Database: input.Database, Root: input.Root, Store: input.Store, Table: input.Table}
}
