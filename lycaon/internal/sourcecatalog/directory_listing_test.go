package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDirectoryNamespaceReusesMembershipAndRetainsByteOrder(t *testing.T) {
	catalog, root := indexFixture(t)
	reader := catalog.Directories.NewDirectoryReader("p", root)
	t.Cleanup(func() { testutil.FailErr(t, "close namespace reader", reader.Close(context.Background())) })
	for _, rel := range []string{"a.txt", "Z/child", ".git/config", ".hidden/child", "node_modules/package/index.js"} {
		writeIndexFile(t, root.Path, rel, "source")
	}
	first, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	testutil.FailErr(t, "read cold namespace", err)
	second, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	testutil.FailErr(t, "reuse namespace", err)
	names := make([]string, 0, len(second.Entries))
	for _, entry := range second.Entries {
		names = append(names, entry.Name)
	}
	if first.Reused || !second.Reused || !slices.Equal(names, []string{".git", ".hidden", "Z", "a.txt", "node_modules"}) {
		t.Fatalf("first reused=%t second=%+v names=%v", first.Reused, second, names)
	}
	writeIndexFile(t, root.Path, "added", "source")
	third, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	testutil.FailErr(t, "revalidate changed namespace", err)
	if third.Reused || len(third.Entries) != len(second.Entries)+1 {
		t.Fatalf("changed membership=%+v", third)
	}
}

func TestDirectoryNamespaceCannotClaimAnOmittedLink(t *testing.T) {
	catalog, root := indexFixture(t)
	reader := catalog.Directories.NewDirectoryReader("p", root)
	t.Cleanup(func() { testutil.FailErr(t, "close namespace reader", reader.Close(context.Background())) })
	writeIndexFile(t, root.Path, "kept", "source")
	testutil.FailErr(t, "create dangling link", os.Symlink("missing", filepath.Join(root.Path, "dangling")))
	_, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	if !errors.Is(err, ErrDirectoryNamespace) {
		t.Fatalf("omitted link completeness=%v", err)
	}
}

func TestDirectoryNamespacePreparationRespectsConsumerBounds(t *testing.T) {
	catalog, root := indexFixture(t)
	reader := catalog.Directories.NewDirectoryReader("p", root)
	t.Cleanup(func() { testutil.FailErr(t, "close namespace reader", reader.Close(context.Background())) })
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		writeIndexFile(t, root.Path, name, "source")
	}
	listing, err := reader.ReadDirectory(t.Context(), ".", 2, nil)
	if !errors.Is(err, ErrDirectoryNamespace) || !listing.Prepared {
		t.Fatalf("bounded preparation=%+v error=%v", listing, err)
	}
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "open bounded structure", err)
	observation, err := store.readObservation(t.Context(), ".")
	testutil.FailErr(t, "read bounded observation", err)
	if observation.Complete || observation.Entries != 3 {
		t.Fatalf("bounded observation=%+v", observation)
	}
	complete, err := reader.ReadDirectory(t.Context(), ".", 5, nil)
	testutil.FailErr(t, "extend bounded observation", err)
	if len(complete.Entries) != 5 {
		t.Fatalf("complete entries=%+v", complete)
	}
}

func TestDirectoryNamespacePagesPreserveEveryNameAndKind(t *testing.T) {
	catalog, root := indexFixture(t)
	reader := catalog.Directories.NewDirectoryReader("p", root)
	t.Cleanup(func() { testutil.FailErr(t, "close namespace reader", reader.Close(context.Background())) })
	for i := range indexBatchSize + 9 {
		writeIndexFile(t, root.Path, fmt.Sprintf("file-%04d", i), "source")
	}
	writeIndexFile(t, root.Path, "Middle/child", "source")
	listing, err := reader.ReadDirectory(t.Context(), ".", indexBatchSize+10, nil)
	testutil.FailErr(t, "read paged membership", err)
	if len(listing.Entries) != indexBatchSize+10 || listing.Entries[0].Name != "Middle" || !listing.Entries[0].IsDir {
		t.Fatalf("paged namespace=%+v", listing)
	}
	for i, entry := range listing.Entries[1:] {
		if entry.Name != fmt.Sprintf("file-%04d", i) || entry.IsDir || entry.IsSymlink {
			t.Fatalf("entry %d=%+v", i, entry)
		}
	}
}

func TestDirectoryNamespaceRejectsCanceledAndEscapingRequests(t *testing.T) {
	catalog, root := indexFixture(t)
	reader := catalog.Directories.NewDirectoryReader("p", root)
	t.Cleanup(func() { testutil.FailErr(t, "close namespace reader", reader.Close(context.Background())) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reader.ReadDirectory(ctx, ".", 10, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled namespace=%v", err)
	}
	for _, dir := range []string{"..", "../outside", root.Path} {
		if _, err := reader.ReadDirectory(t.Context(), dir, 10, nil); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("escaping directory %q=%v", dir, err)
		}
	}
}

func TestUnwatchedDirectoryWithEqualStampsVerifiesNamesAndKinds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rename bool
		names  []string
	}{
		{"renamed", true, []string{"new"}},
		{"added", false, []string{"added", "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, root := indexFixture(t)
			writeIndexFile(t, root.Path, "old", "source")
			reader := catalog.Directories.NewDirectoryReader("p", root)
			_, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
			testutil.FailErr(t, "collect initial membership", err)
			testutil.FailErr(t, "publish initial membership", reader.Close(t.Context()))
			cached, err := reader.store.readObservation(t.Context(), ".")
			testutil.FailErr(t, "read initial observation", err)
			if tc.rename {
				testutil.FailErr(t, "rename old entry", os.Rename(filepath.Join(root.Path, "old"), filepath.Join(root.Path, "new")))
			} else {
				writeIndexFile(t, root.Path, "added", "source")
			}
			info, err := os.Stat(root.Path)
			testutil.FailErr(t, "stat renamed namespace", err)
			// Model a filesystem that gave the old and new namespaces the same stamp.
			cached.Stamp = fspath.ObserveFile(info)
			var names []string
			result, reused, err := collectDirectoryObservation(t.Context(), reader.store, ".", cached, nil, func() int { return len(tc.names) + 1 }, func(batch directoryDiscovery) error {
				for _, node := range batch.nodes {
					names = append(names, node.name)
				}
				return nil
			})
			testutil.FailErr(t, "read matching stamp after rename", err)
			slices.Sort(names)
			work := reader.store.work.snapshot()
			if work.DirReads != 3 || work.MembershipValidationReads != 1 {
				t.Fatalf("cold read and equal-stamp validation and rebuild: %+v", work)
			}
			if reused || !result.Complete || !slices.Equal(names, tc.names) {
				t.Fatalf("mutation with equal stamps: reused=%t complete=%t names=%v", reused, result.Complete, names)
			}
		})
	}
}

func TestDirectoryMembershipComparisonRejectsDuplicateOrIncompleteBatches(t *testing.T) {
	catalog, root := indexFixture(t)
	writeIndexFile(t, root.Path, "a", "")
	writeIndexFile(t, root.Path, "b", "")
	reader := catalog.Directories.NewDirectoryReader("p", root)
	_, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	testutil.FailErr(t, "collect two entries", err)
	testutil.FailErr(t, "publish two entries", reader.Close(t.Context()))
	cached, err := reader.store.readObservation(t.Context(), ".")
	testutil.FailErr(t, "read two entries", err)
	cases := []struct {
		name     string
		nodes    []indexNode
		complete bool
		failure  error
	}{
		{name: "duplicate", nodes: []indexNode{{name: "a"}, {name: "a"}}, complete: true},
		{name: "kind changed", nodes: []indexNode{{name: "a", isSymlink: true}}, complete: true},
		{name: "incomplete", nodes: []indexNode{{name: "a"}, {name: "b"}}},
		{name: "admission lost", failure: errObservationChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			match, err := matchDirectoryMembership(t.Context(), reader.store, cached, func(visit func(directoryDiscovery) error) (DirectoryObservation, error) {
				if tc.failure != nil {
					return DirectoryObservation{}, tc.failure
				}
				return DirectoryObservation{Complete: tc.complete, Entries: len(tc.nodes)}, visit(directoryDiscovery{nodes: tc.nodes})
			})
			if match || !errors.Is(err, tc.failure) {
				t.Fatalf("match=%t, error=%v; want invalid membership with error %v", match, err, tc.failure)
			}
		})
	}
}

func TestWatchedFourDirectoryMembershipReads(t *testing.T) {
	catalog, root := indexFixture(t)
	dirs := []string{".", "src", "pkg", ".hidden"}
	deliveries := watchCatalogRoot(t, root.Path)
	setup := deliveries.Begin()
	for _, dir := range dirs[1:] {
		setup.Write(t, dir+"/target.go", []byte("source"))
	}
	setup.Await(t)
	read := func(changed string, wantReads int64) {
		t.Helper()
		reader := catalog.Directories.NewDirectoryReader("p", root)
		for _, dir := range dirs {
			if !repochange.DirWatched(root.Path, dir) {
				t.Fatalf("missing watch for %s", dir)
			}
			listing, err := reader.ReadDirectory(t.Context(), dir, 0, nil)
			testutil.FailErr(t, "read watched directory", err)
			if dir == "src" && changed != "" && !slices.ContainsFunc(listing.Entries, func(entry Entry) bool { return entry.Name == changed }) {
				t.Fatalf("src listing missing %s: %+v", changed, listing)
			}
		}
		testutil.FailErr(t, "publish watched directories", reader.Close(t.Context()))
		work := reader.store.work.snapshot()
		if work.DirReads != wantReads || work.MembershipValidationReads != 0 || work.PublishedBatches != 0 {
			t.Fatalf("want %d watched directory reads: %+v", wantReads, work)
		}
	}
	read("", 4)
	read("", 4)
	for i, name := range []string{"added.go", "second.go"} {
		change := deliveries.Begin()
		change.Write(t, "src/"+name, []byte("changed"))
		change.Await(t)
		catalog.InvalidateRoot(root.Path, "src/"+name)
		read(name, int64(5+i))
	}
	read("second.go", 6)
}
