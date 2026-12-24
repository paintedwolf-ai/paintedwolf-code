package app

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/pathreads"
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
	if len(parts) == 0 || sub.WatchID == "" {
		return ctx, func(error) {}
	}
	f.mu.Lock()
	set, known := f.sets[sub.WatchID]
	if !known {
		set = pathnotice.New(pathnotice.Subscribed, func(string) { f.changed(parts) })
		f.sets[sub.WatchID] = set
	}
	f.mu.Unlock()
	full := false
	ctx = pathreads.WithObserver(ctx, func(_ pathreads.Kind, path string) error {
		_, err := set.Arm(path)
		if errors.Is(err, pathnotice.ErrLimit) {
			full = true
			return &queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "followed_paths", Message: err.Error()}
		}
		return err
	})
	return ctx, func(err error) {
		if err == nil {
			set.Keep()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		current := f.sets[sub.WatchID] == set
		if full || err != nil && !known || !current {
			set.Close()
			if current {
				delete(f.sets, sub.WatchID)
			}
		}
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
