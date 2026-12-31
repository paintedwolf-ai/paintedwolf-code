package evidence

import (
	"slices"
	"testing"
)

// A directory a network read filled holds custody for itself and every file
// below it. A later whole-file record on one file decides that file; a later
// tree decides over an earlier file record. Nothing outside the tree is held.
func TestTreeCustodyCoversItsFilesUntilALaterWholeFileRecord(t *testing.T) {
	const origin = "https://git.example.test/org/repo.git"
	const redownloadOrigin = "https://mirror.example.test/org/repo.git"
	tree := Record{Handle: "http_response#1", Kind: "http_response", Shape: ShapeSurfaceSnapshot, SourceTool: "command", Path: "repo", Custody: FileCustody{External: true, Tree: true}}
	tree.touchURL(origin)
	tree.SetCustodySeq(5)
	localBefore := Record{Handle: "write#1", Kind: "write", Shape: ShapeStructuredEvent, SourceTool: "write", Path: "repo/notes.md"}
	localBefore.SetCustodySeq(3)
	partialAfter := Record{Handle: "edit#1", Kind: "edit", Shape: ShapeStructuredEvent, SourceTool: "edit", Path: "repo/partial.go"}
	localAfter := Record{Handle: "write#2", Kind: "write", Shape: ShapeStructuredEvent, SourceTool: "write", Path: "repo/README.md"}
	localAfter.SetCustodySeq(7)
	ledger := AssembleLedger([]Record{localBefore, tree, partialAfter, localAfter})

	for path, wantHeld := range map[string]bool{
		"repo":                 true,
		"repo/src/main.go":     true,
		"repo/notes.md":        true,
		"repo/partial.go":      true,
		"repo/README.md":       false,
		"other/file.go":        false,
		"repository/inside.go": false,
	} {
		custody := ExternalCustody(ledger, []string{path})
		if custody.Held != wantHeld {
			t.Errorf("%s: Held = %v, want %v (urls=%v)", path, custody.Held, wantHeld, custody.URLs)
		}
		var wantURLs []string
		if wantHeld {
			wantURLs = []string{origin}
		}
		if !slices.Equal(custody.URLs, wantURLs) {
			t.Errorf("%s: URLs = %v, want %v", path, custody.URLs, wantURLs)
		}
	}

	// A later redownload over the tree re-establishes custody on repo/README.md with the new origin.
	redownload := Record{Handle: "http_response#2", Kind: "http_response", Shape: ShapeSurfaceSnapshot, SourceTool: "command", Path: "repo", Custody: FileCustody{External: true, Tree: true}}
	redownload.touchURL(redownloadOrigin)
	redownload.SetCustodySeq(9)
	ledgerRedownloaded := AssembleLedger([]Record{localBefore, tree, partialAfter, localAfter, redownload})
	if got := ExternalCustody(ledgerRedownloaded, []string{"repo/README.md"}); !got.Held || !slices.Equal(got.URLs, []string{redownloadOrigin}) {
		t.Fatalf("repo/README.md after redownload = %+v, want Held=true URLs=[%s]", got, redownloadOrigin)
	}

	// Addressless tree custody still holds descendants with Held=true and empty URLs.
	addresslessTree := Record{Handle: "http_response#3", Kind: "http_response", Shape: ShapeSurfaceSnapshot, SourceTool: "command", Path: "anon", Custody: FileCustody{External: true, Tree: true}}
	addresslessTree.SetCustodySeq(2)
	anonLedger := AssembleLedger([]Record{addresslessTree})
	if got := ExternalCustody(anonLedger, []string{"anon/file.go"}); !got.Held || len(got.URLs) != 0 {
		t.Fatalf("addressless tree descendant = %+v, want Held=true and no URLs", got)
	}

	decoded := Record{}
	ApplyRecordAux(&decoded, CloneRecordForStore(tree))
	if !decoded.Custody.Tree || !decoded.Custody.External || decoded.CustodySeq() != 5 {
		t.Fatalf("tree custody lost in the store round trip: %+v", decoded.Custody)
	}
}

func TestProjectRootCustodyDoesNotBleedOntoWindowsDriveKeys(t *testing.T) {
	const origin = "https://git.example.test/org/repo.git"
	rootTree := Record{Handle: "http_response#1", Kind: "http_response", Shape: ShapeSurfaceSnapshot, SourceTool: "command", Path: ".", Custody: FileCustody{External: true, Tree: true}}
	rootTree.touchURL(origin)
	rootTree.SetCustodySeq(1)
	ledger := AssembleLedger([]Record{rootTree})

	for path, held := range map[string]bool{
		"notes.md":       true,
		"sub/a.txt":      true,
		"C:/temp/a.txt":  false,
		"C:/a.txt":       false,
		"/tmp/a.txt":     false,
		"@scratch/a.txt": false,
	} {
		urls := ExternalCustody(ledger, []string{path}).URLs
		if got := slices.Equal(urls, []string{origin}); got != held {
			t.Errorf("%s: custody %v, want held=%v", path, urls, held)
		}
	}
}
