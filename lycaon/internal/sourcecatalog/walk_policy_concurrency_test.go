package sourcecatalog

import (
	"slices"
	"sync"
	"testing"
)

func TestSharedFullBuildPolicyPublicationDuringIndexScopeChange(t *testing.T) {
	store := &indexStore{
		storeCore: storeCore{root: Root{ID: "project-root", Path: t.TempDir()}},
		stores:    &TreeStores{},
	}
	rootPolicy := defaultCatalogPolicy(store.root.Path).forRoot(store.root)
	store.policy = rootPolicy
	ctx := t.Context()
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		for range 20 {
			handled, flight, err := store.stores.sharedStructure.prepareFullBuild(ctx, store, 0)
			flight.finish()
			if err != nil || handled || flight == nil {
				t.Errorf("prepare root inventory got handled=%v, shared=%v, err=%v", handled, flight != nil, err)
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		<-start
		for range 20 {
			if budget := store.walkPolicy().budgets; budget != rootPolicy.budgets {
				t.Errorf("index scope got budget %v, want %v", budget, rootPolicy.budgets)
				return
			}
			changed, relevant := store.scopeChanges([]string{"src"})
			if !relevant || !slices.Equal(changed, []string{"src"}) {
				t.Errorf("index scope got paths=%v, relevant=%v", changed, relevant)
				return
			}
		}
	}()
	close(start)
	workers.Wait()
}
