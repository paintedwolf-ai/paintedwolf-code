package sourcecatalog

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCheckpointCompactsIncompleteHeadWithoutWritingIt(t *testing.T) {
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
	old, err := store.retainGeneration(0, true)
	testutil.FailErr(t, "pin old incomplete head", err)
	defer old.Release()
	written, err := store.checkpointStructure(ctx)
	testutil.FailErr(t, "maintain partial head", err)
	defer store.structure.close()
	if written || store.structure.complete || len(store.structure.segments) != 1 || old.value == store.structure {
		t.Fatal("partial publication was persisted or not compacted")
	}
	for _, g := range []*structuralGeneration{old.value, store.structure} {
		d, ok, err := g.directories.Get(ctx, ".")
		testutil.FailErr(t, "read partial head", err)
		if !ok || d.observation.Complete || d.observation.Sequence != structuralCompactionSegments {
			t.Fatal("partial observation changed")
		}
	}
}
