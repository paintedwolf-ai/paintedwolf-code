package sourcecatalog

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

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

// A waiting search must be admitted before a background declaration scan
// finishes, not after it.
func TestBackgroundDeclarationScanGivesWayBetweenChunks(t *testing.T) {
	resources := []backgroundwork.Resource{backgroundwork.ResourceMetadata, backgroundwork.ResourceCPU}
	cat := newTestDeclCatalog(t)
	cat.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 1, PerLane: 1}, backgroundwork.ResourceCPU: {Total: 1},
	})
	root := Root{ID: "r1", Path: t.TempDir()}
	const files = 40
	for i := range files {
		writeDeclFile(t, root.Path, fmt.Sprintf("f%02d.go", i), "DECL function Name\n")
	}
	parse := &stubDeclExtractor{version: "test-v1"}
	ext := &stubDeclExtractor{version: parse.version}
	admittedAfter := make(chan int64, 1)
	var first sync.Once
	ext.extract = func(ctx context.Context, path string, data []byte) declindex.DeclarationExtraction {
		first.Do(func() {
			work := ctx.Value(metadataWorkKey{}).(*metadataWork)
			release := work.release
			work.release = func() {
				release()
				search, err := cat.Trees.broker.Acquire(context.WithoutCancel(ctx), backgroundwork.Request{Lane: root.Path, Resources: resources})
				if err == nil {
					search()
				}
				admittedAfter <- parse.calls.Load()
			}
		})
		return parse.ExtractDeclarations(ctx, path, data)
	}
	cat.Trees.WarmDeclarations(t.Context(), "p1", root, FileScope{}, ext)
	if parsed := testutil.Receive(t, "the search is admitted", admittedAfter); parsed == 0 || parsed >= files {
		t.Fatalf("search admitted after %d of %d files", parsed, files)
	}
}
