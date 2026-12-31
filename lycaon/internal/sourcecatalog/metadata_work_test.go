package sourcecatalog

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMetadataDiscoveryYieldsItsLaneBetweenBatches(t *testing.T) {
	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceMetadata: {Total: 1, PerLane: 1}})
	request := backgroundwork.Request{Lane: "root", Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}}
	ctx, release, err := admitMetadata(t.Context(), broker, request, fspath.Volumes{}, "root")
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
			if err := nextMetadataEntry(ctx, "root"); err != nil {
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

// A discovery holds the capacity of the volume it is reading, also where its
// tree crosses into another one.
func TestMetadataDiscoveryHoldsTheVolumeItReads(t *testing.T) {
	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 1, PerVolume: true},
	})
	request := backgroundwork.Request{Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}}
	free := func(volume string) bool {
		probe := request
		probe.Volume = volume
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		release, err := broker.Acquire(ctx, probe)
		if err == nil {
			release()
		}
		return err == nil
	}
	volumes := fspath.NewVolumes([]string{"/", "/project/share"}, "/project")
	ctx, release, err := admitMetadata(t.Context(), broker, request, volumes, "/project")
	testutil.FailErr(t, "admit discovery", err)
	for _, step := range []struct{ path, held, other string }{
		{"/project/a", "/", "/project/share"},
		{"/project/share", "/project/share", "/"},
		{"/project/share/a", "/project/share", "/"},
		{"/project/z", "/", "/project/share"},
	} {
		testutil.FailErr(t, "read "+step.path, nextMetadataEntry(ctx, step.path))
		if free(step.held) || !free(step.other) {
			t.Fatalf("reading %s holds the wrong volume", step.path)
		}
	}
	release()
	if !free("/") || !free("/project/share") {
		t.Fatal("a finished discovery kept a volume")
	}
}

// Folders that never answer hold the capacity of their own volumes. The lists
// and the file index of a folder elsewhere are built meanwhile.
func TestUnreachableFoldersLeaveOthersTheirPlaces(t *testing.T) {
	catalog, reachable := indexFixture(t)
	writeIndexFile(t, reachable.Path, "a.txt", "")
	unreachable := t.TempDir()
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		return fspath.NewVolumes([]string{"/", unreachable}, dir)
	}
	build, answered := catalog.build, make(chan struct{})
	entered := make(chan struct{}, 32)
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		if roots[0].Path != reachable.Path {
			entered <- struct{}{}
			<-answered
		}
		return build(ctx, roots, policy)
	}
	var stuck sync.WaitGroup
	t.Cleanup(func() {
		close(answered)
		stuck.Wait()
	})
	capacity := catalog.Trees.broker.Capacity()
	for i := range int(capacity[string(backgroundwork.ResourceMetadata)]) {
		root := Root{ID: "r", Path: filepath.Join(unreachable, string(rune('a'+i)))}
		catalog.CurrentSettled(t.Context(), "p", []Root{root})
		<-entered
	}
	for i := range int(capacity[string(backgroundwork.ResourceDirectory)]) {
		release, err := catalog.Trees.broker.Acquire(t.Context(), backgroundwork.Request{
			Lane: string(rune('a' + i)), Volume: unreachable,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory},
		})
		testutil.FailErr(t, "read an unreachable directory", err)
		stuck.Go(func() {
			<-answered
			release()
		})
	}

	list, _, err := catalog.ObserveWithin(t.Context(), "p", []Root{reachable}, time.Minute)
	testutil.FailErr(t, "list the reachable folder", err)
	if len(list.Entries) != 1 {
		t.Fatalf("list of the reachable folder = %+v", list.Entries)
	}
	if paths := indexedPaths(t, waitIndex(t, catalog, reachable), FileScope{}); len(paths) != 1 {
		t.Fatalf("index of the reachable folder = %v", paths)
	}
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
