package sourcecatalog

import (
	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/testutil"
	"sync"
	"testing"
)

func TestFileCountReturnsUnknownWhileDiscoveryContinues(t *testing.T) {
	c, root := indexFixture(t)
	writeIndexFile(t, root.Path, "file.txt", "source")
	release, err := c.Trees.broker.Acquire(t.Context(), backgroundwork.Request{
		Key: "held", Lane: root.Path, Priority: backgroundwork.PriorityInteractive,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	})
	testutil.FailErr(t, "hold index preparation", err)
	defer release()
	ctx := t.Context()
	scope := FileScope{Audience: AgentAudience, IncludeHidden: true}
	files, err := c.Trees.RootFileCount(ctx, "p", root, scope, 0)
	testutil.FailErr(t, "nonblocking cold count", err)
	if files.Measured {
		t.Fatalf("blocked discovery invented a measurement: %+v", files)
	}
	release()
	testutil.WaitFor(t, "the file count is measured", func() bool {
		files, err = c.Trees.RootFileCount(t.Context(), "p", root, scope, 0)
		return err == nil && files.Measured
	})
	if files.Count != 1 {
		t.Fatalf("background discovery lost the file: %+v", files)
	}
}

func TestMetadataDiscoveryYieldsItsLaneBetweenBatches(t *testing.T) {
	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceMetadata: {Total: 1, PerLane: 1}})
	request := backgroundwork.Request{Lane: "root", Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}}
	ctx, release, err := admitMetadata(t.Context(), broker, request)
	testutil.FailErr(t, "admit discovery", err)
	defer release()
	work := ctx.Value(metadataWorkKey{}).(*metadataWork)
	yielded, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(resume) })
	initialRelease := work.release
	work.release = func() {
		initialRelease()
		other, acquireErr := broker.Acquire(t.Context(), request)
		if acquireErr != nil {
			return
		}
		close(yielded)
		<-resume
		other()
	}
	finished := make(chan error, 1)
	go func() {
		for range metadataWorkBatch {
			if err := nextMetadataEntry(ctx); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	select {
	case <-yielded:
	case err := <-finished:
		t.Fatalf("discovery did not yield its metadata lane: %v", err)
	}
	once.Do(func() { close(resume) })
	testutil.FailErr(t, "continue discovery", <-finished)
}
