package sourcecatalog

import (
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
)

// Refreshing promises a newer generation. A pass that has published its last
// generation is still running, but nothing newer is coming unless its epoch
// asked for another pass.
func TestRefreshingMeansANewerGenerationIsPending(t *testing.T) {
	root := Root{ID: "r", Path: t.TempDir()}
	pass := func() *storeCore {
		core := &storeCore{root: root, building: true}
		core.status = TreeStatus{State: StateWarming}
		return core
	}
	published := TreeStatus{State: StateReady, Revision: 1, Complete: true}

	running := pass()
	if !running.refreshingLocked() {
		t.Fatal("a pass that has not published its last generation is refreshing")
	}

	settled := pass()
	settled.publishFinalLocked(published, repochange.CurrentEpoch(root.Path))
	if settled.refreshingLocked() {
		t.Fatal("the pass's own final generation reported a newer one behind it")
	}

	overtaken := pass()
	epoch := repochange.CurrentEpoch(root.Path)
	repochangetest.Touch(t, root.Path)
	overtaken.publishFinalLocked(published, epoch)
	if !overtaken.refreshingLocked() {
		t.Fatal("a write that overtook the pass must ask for a newer generation")
	}

	changed := pass()
	changed.publishFinalLocked(published, repochange.CurrentEpoch(root.Path))
	changed.recordChanges([]string{"a.go"})
	if !changed.refreshingLocked() {
		t.Fatal("a change after publication must ask for a newer generation")
	}
}

// heldTail is an index store whose passes stop between publishing their final
// generation and ending, until the test releases them.
type heldTail struct {
	*indexStore
	settled chan struct{}
	release func()
}

func newHeldTail(t *testing.T) (*Catalog, *heldTail) {
	t.Helper()
	c := treeTestCatalog(t)
	root := Root{ID: "r", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "source")
	s := &heldTail{indexStore: projectIndex(t, c, root), settled: make(chan struct{}, 4)}
	tail := make(chan struct{})
	s.release = sync.OnceFunc(func() { close(tail) })
	t.Cleanup(s.release)
	s.mu.Lock()
	s.diagBeforeAdmit = func() {
		s.settled <- struct{}{}
		<-tail
	}
	s.mu.Unlock()
	return c, s
}

// settlePass starts a pass and returns once it has published its final generation.
func (s *heldTail) settlePass(t *testing.T) uint64 {
	t.Helper()
	if _, err := openStore(t.Context(), s.indexStore, 0); err != nil {
		t.Fatalf("open store: %v", err)
	}
	select {
	case <-s.settled:
	case <-t.Context().Done():
		t.Fatal("the pass did not settle")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.Revision
}

// finish releases the tail and waits for reconciliation to end.
func (s *heldTail) finish(t *testing.T) {
	t.Helper()
	s.release()
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("reconciliation did not end")
	}
}

// A write that lands after a pass settled, while the pass still runs its tail,
// is newer than the published generation: a read reports it as refreshing and
// the running pass builds it before it exits.
func TestWriteDuringSettledPassTailRequestsNewerGeneration(t *testing.T) {
	_, s := newHeldTail(t)
	first := s.settlePass(t)

	repochangetest.Touch(t, s.root.Path)
	status, err := openStore(t.Context(), s.indexStore, 0)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if !status.Refreshing {
		t.Fatalf("status after write = %+v, want refreshing behind the settled generation", status)
	}

	s.finish(t)
	if len(s.settled) != 1 {
		t.Fatalf("the write reached %d passes, want 1", len(s.settled))
	}
	status, err = openStore(t.Context(), s.indexStore, 0)
	if err != nil || status.Refreshing || status.Revision <= first {
		t.Fatalf("status after second pass = %+v, %v; want a settled generation after %d", status, err, first)
	}
}

// A change the index does not represent, delivered while a settled pass runs its
// tail, leaves the published generation current: no second pass follows.
func TestUnrepresentedChangeDuringSettledPassTailKeepsGeneration(t *testing.T) {
	c, s := newHeldTail(t)
	s.settlePass(t)

	repochangetest.Touch(t, s.root.Path)
	c.Trees.observeTreeEpoch(s.root.Path)
	status, err := openStore(t.Context(), s.indexStore, 0)
	if err != nil || status.Refreshing {
		t.Fatalf("status after unrepresented change = %+v, %v; want the settled generation current", status, err)
	}
	s.finish(t)
	if len(s.settled) != 0 {
		t.Fatalf("an unrepresented change started %d more passes", len(s.settled))
	}
	status, err = openStore(t.Context(), s.indexStore, 0)
	if err != nil || status.Refreshing {
		t.Fatalf("status after the pass ended = %+v, %v; want no pass for an unrepresented change", status, err)
	}
}
