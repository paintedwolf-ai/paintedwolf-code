package sourcecatalog

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCompactCheckpointPinNotifiesListenersAfterReleasingPublicationGates(t *testing.T) {
	ctx := t.Context()
	store := checkpointTestStore(t)
	store.initializeStructureLocked()
	for seq := 1; seq <= structuralCompactionSegments; seq++ {
		b, err := newStructuralBuilder(store, store.structure)
		testutil.FailErr(t, "start partial publication", err)
		idx, obs, err := b.children(ctx, ".")
		testutil.FailErr(t, "get partial root", err)
		obs.Path, obs.FirstListed, obs.Sequence = ".", 1, int64(seq)
		testutil.FailErr(t, "save partial root", b.save(ctx, idx, obs))
		g, err := b.seal(ctx, int64(seq))
		testutil.FailErr(t, "seal partial generation", err)
		b.close()
		store.mu.Lock()
		releases := store.installStructureLocked(g)
		store.mu.Unlock()
		releases.run()
	}

	listenerCalled := false
	var gateErr, freezeErr error
	stop := store.stores.Directories.SubscribeNavigation(store.root, func() {
		listenerCalled = true
		probeCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if release, err := store.acquirePublicationGate(probeCtx); err != nil {
			gateErr = err
		} else {
			release()
		}
		if thaw, err := store.freezeStructurePublication(probeCtx); err != nil {
			freezeErr = err
		} else {
			thaw()
		}
	})
	defer stop()

	pin, err := store.retainGeneration(0, true)
	testutil.FailErr(t, "pin head for compaction", err)
	defer pin.Release()

	compacted, err := store.compactCheckpointPin(ctx, pin)
	testutil.FailErr(t, "compactCheckpointPin", err)
	if compacted == nil {
		t.Fatal("compactCheckpointPin returned nil replacement pin")
	}
	defer compacted.Release()

	if !listenerCalled {
		t.Fatal("navigation listener was not called after compaction")
	}
	if gateErr != nil {
		t.Fatalf("publication gate was still held during navigation listener callback: %v", gateErr)
	}
	if freezeErr != nil {
		t.Fatalf("publication freeze was still held during navigation listener callback: %v", freezeErr)
	}
}
