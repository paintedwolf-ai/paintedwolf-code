package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

type simpleDeclExtractor struct {
	extracted atomic.Int32
}

func (e *simpleDeclExtractor) ParserVersion() string { return "v1" }

func (e *simpleDeclExtractor) ExtractDeclarations(_ context.Context, _ string, content []byte) declindex.DeclarationExtraction {
	e.extracted.Add(1)
	var decls []declindex.ExtractedDeclaration
	for idx, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "DECL" {
			decls = append(decls, declindex.ExtractedDeclaration{Name: fields[2], Kind: fields[1], Line: idx + 1})
		}
	}
	return declindex.DeclarationExtraction{Supported: true, Declarations: decls}
}

func TestDeclIndexRecheckAcquiresEachFilesVolumeSlot(t *testing.T) {
	rootDir := t.TempDir()
	subDir := filepath.Join(rootDir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o755))
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL function Alpha\n"), 0o600))
	testutil.FailErr(t, "write sub/z.go", os.WriteFile(filepath.Join(subDir, "z.go"), []byte("DECL function Zeta\n"), 0o600))

	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 2, PerLane: 1, PerVolume: 1},
	})
	volumes := fspath.NewVolumes([]string{"/", subDir}, rootDir)
	free := func(vol string) bool {
		probeCtx, cancel := context.WithCancel(t.Context())
		cancel()
		release, err := broker.Acquire(probeCtx, backgroundwork.Request{
			Lane: "probe", Volume: vol,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
		})
		if err != nil {
			return false
		}
		release()
		return true
	}

	ext := &simpleDeclExtractor{}
	var recheckChecks []string
	storeDir := t.TempDir()
	mgr := declindex.NewManager(declindex.Host{
		DirPath: func() (string, error) { return storeDir, nil },
		NextMetadataEntry: func(ctx context.Context, path string) error {
			if err := nextMetadataEntry(ctx, path); err != nil {
				return err
			}
			// After both files have been extracted, subsequent calls belong to
			// recheckChunk (the second look before publication).
			if ext.extracted.Load() == 2 {
				rel, err := filepath.Rel(rootDir, path)
				if err != nil {
					return err
				}
				rel = filepath.ToSlash(rel)
				recheckChecks = append(recheckChecks, rel)
				switch rel {
				case "a.go":
					if free("/") || !free(subDir) {
						t.Errorf("recheckChunk on a.go held wrong volume (rootFree=%v subFree=%v)", free("/"), free(subDir))
					}
				case "sub/z.go":
					if !free("/") || free(subDir) {
						t.Errorf("recheckChunk on sub/z.go held wrong volume (rootFree=%v subFree=%v)", free("/"), free(subDir))
					}
				}
			}
			return nil
		},
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	bgCtx, release, err := admitMetadata(t.Context(), broker, backgroundwork.Request{
		Lane: "decl", Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	}, volumes, rootDir)
	testutil.FailErr(t, "admit decl background work", err)
	defer release()

	res, err := mgr.Enumerate(bgCtx, "p1|r1", declindex.Query{
		ProjectID:      "p1",
		RootID:         "r1",
		RootPath:       rootDir,
		Scope:          declindex.Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:      ext,
		BackgroundWarm: true,
	})
	testutil.FailErr(t, "enumerate across two volumes", err)
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %+v, want 2", res.Rows)
	}
	if len(recheckChecks) != 2 || recheckChecks[0] != "a.go" || recheckChecks[1] != "sub/z.go" {
		t.Fatalf("recheckChunk volume acquisitions = %v, want [a.go sub/z.go]", recheckChecks)
	}

	// If acquiring the volume slot fails during recheckChunk, the batch fails
	// without publishing the file or recording it as changed/missing.
	ext2 := &simpleDeclExtractor{}
	storeDir2 := t.TempDir()
	slotErr := errors.New("volume slot refused during recheck")
	mgr2 := declindex.NewManager(declindex.Host{
		DirPath: func() (string, error) { return storeDir2, nil },
		NextMetadataEntry: func(ctx context.Context, path string) error {
			if ext2.extracted.Load() == 2 {
				return slotErr
			}
			return nextMetadataEntry(ctx, path)
		},
	})
	t.Cleanup(func() { mgr2.Clear(context.Background()) })

	failRes, err := mgr2.Enumerate(bgCtx, "p1|r2", declindex.Query{
		ProjectID:      "p1",
		RootID:         "r2",
		RootPath:       rootDir,
		Scope:          declindex.Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:      ext2,
		BackgroundWarm: true,
	})
	if !errors.Is(err, slotErr) {
		t.Fatalf("enumerate with recheck slot error = %v, want %v", err, slotErr)
	}
	if len(failRes.Errors) != 0 {
		t.Fatalf("recheck slot error recorded file errors = %+v, want none", failRes.Errors)
	}
	warmCheck, err := mgr2.Enumerate(t.Context(), "p1|r2", declindex.Query{
		ProjectID: "p1",
		RootID:    "r2",
		RootPath:  rootDir,
		Scope:     declindex.Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: ext2,
		WarmOnly:  true,
	})
	testutil.FailErr(t, "warm-only check after aborted recheck", err)
	if len(warmCheck.Rows) != 0 {
		t.Fatalf("aborted recheck published rows = %+v, want none", warmCheck.Rows)
	}
}
