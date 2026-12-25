package declindex

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWarmCoalescesWhileWorkerOwnsPublication(t *testing.T) {
	m := newTestManager(t)
	root := t.TempDir()
	store, err := m.StoreFor(Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
	testutil.FailErr(t, "open warm store", err)
	t.Cleanup(func() { testutil.FailErr(t, "drain warm store", m.Drain(context.Background())) })
	ext := &testVersionedExtractor{version: "v1"}
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}, ext, func(context.Context) {
		close(started)
		<-release
	})
	testutil.AwaitClosed(t, "warm worker admitted", started)
	store.mu.Lock()
	done := store.warmDone
	store.mu.Unlock()
	m.Warm(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root}, ext, func(context.Context) {
		t.Error("second worker ran during active warm")
	})
	store.mu.Lock()
	same := store.warming && done != nil && store.warmDone == done
	store.mu.Unlock()
	if !same {
		t.Fatal("duplicate submission replaced the active worker")
	}
	unblock()
	testutil.AwaitClosed(t, "warm publication complete", done)
	store.mu.Lock()
	warming := store.warming
	store.mu.Unlock()
	if warming {
		t.Fatal("worker completed without releasing the warm slot")
	}
}
