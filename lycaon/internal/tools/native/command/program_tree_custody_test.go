package command

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A tree a network read filled earlier in the program holds custody for the
// files a later operation reads from it, until the program replaces one. The
// tree can be the project itself.
func TestProgramTreeCustodyReachesLaterReads(t *testing.T) {
	const origin = "https://git.example.test/org/repo.git"
	for _, tree := range []string{"repo", "."} {
		root := t.TempDir()
		run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
		clone := run.beginOpTracker()
		clone.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{origin}, WrittenTrees: []string{filepath.Join(root, tree)}})
		run.finishOpTracker(t.Context(), clone, outputStreamClass{}, false, outputStreamClass{}, false)

		inside := run.normalizeProvenancePath(filepath.Join(root, tree, "src", "main.go"))
		if urls := mustLookupCustody(t, run, []string{inside}); !urls.Held || !slices.Equal(urls.URLs, []string{origin}) {
			t.Fatalf("file under the cloned tree %s: custody %+v", tree, urls)
		}
		outside := run.normalizeProvenancePath(filepath.Join(t.TempDir(), "other.go"))
		if urls := mustLookupCustody(t, run, []string{outside}); urls.Held {
			t.Fatalf("file outside the tree %s held custody %+v", tree, urls)
		}
		run.provenance.origins.replaceAt(inside, evidence.ExternalContent{}, false, nil)
		if urls := mustLookupCustody(t, run, []string{inside}); urls.Held {
			t.Fatalf("replaced file kept the custody of the tree %s: %+v", tree, urls)
		}
	}
}

// An owner that reads a store a network read filled, a Git repository's
// object store after a quiet fetch, delivers that custody to the streams it
// writes, and the files it fills from the store inherit it.
func TestContentReadCarriesTheStoresCustody(t *testing.T) {
	root := t.TempDir()
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
	const origin = "https://git.example.test/org/repo.git"
	objects := filepath.Join(root, "repo", ".git")
	fetch := run.beginOpTracker()
	fetch.addExchange(evidence.ExchangeProvenance{External: true, ObservedURLs: []string{origin}, WrittenTrees: []string{objects}})
	run.finishOpTracker(t.Context(), fetch, outputStreamClass{}, false, outputStreamClass{}, false)

	show := run.beginOpTracker()
	run.recordReadPath(t.Context(), show, run.normalizeProvenancePath(objects))
	if urls := show.contentOrigins(); !urls.Held || !slices.Equal(urls.URLs, []string{origin}) {
		t.Fatalf("a read of the fetched store carries custody %+v", urls)
	}
	run.finishOpTracker(t.Context(), show, outputStreamClass{}, false, outputStreamClass{}, false)

	merged := filepath.Join(root, "repo", "src", "main.go")
	merge := run.beginOpTracker()
	joinFile(t, run, objects, merged)
	run.finishOpTracker(t.Context(), merge, outputStreamClass{}, false, outputStreamClass{}, false)
	if urls := mustLookupCustody(t, run, []string{run.normalizeProvenancePath(merged)}); !urls.Held || !slices.Equal(urls.URLs, []string{origin}) {
		t.Fatalf("a file merged from the fetched store: custody %+v", urls)
	}

	local := run.beginOpTracker()
	joinFile(t, run, filepath.Join(root, "own", ".git"), filepath.Join(root, "own", "a.go"))
	run.finishOpTracker(t.Context(), local, outputStreamClass{}, false, outputStreamClass{}, false)
	if urls := mustLookupCustody(t, run, []string{run.normalizeProvenancePath(filepath.Join(root, "own", "a.go"))}); urls.Held {
		t.Fatalf("a store no network read filled gave custody %+v", urls)
	}
}

func joinFile(t *testing.T, run *programRun, source, file string) {
	t.Helper()
	recordOrigins, err := run.fileChangeObserver(t.Context(), nil)()
	testutil.FailErr(t, "read the origins", err)
	recordOrigins(evidence.FileChange{Kind: evidence.FileJoined, Path: file, From: []string{source}})
}

// A move knows what it moves. The new place may be gone or unreadable when the
// move is recorded.
func TestAMovedFolderIsRecordedWithoutLookingAtIt(t *testing.T) {
	root := t.TempDir()
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
	const origin = "https://git.example.test/org/repo.git"
	run.provenance.origins.replaceAt("repo/page.txt", evidence.ExternalContentFrom(origin), false, nil)
	run.recordFileChange(evidence.FileChange{Kind: evidence.FileMoved, From: []string{filepath.Join(root, "repo")}, Path: filepath.Join(root, "moved"), Folder: true}, nil, sessionOrigins{}, nil)
	if urls := run.provenance.origins.of("moved/page.txt", sessionOrigins{}); !urls.Held || !slices.Equal(urls.URLs, []string{origin}) {
		t.Fatalf("the moved file has the origin %+v", urls)
	}
}
