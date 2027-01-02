package grammars

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/odvcencio/gotreesitter"
)

// swiftCorpusStatus records the expected parse outcome for one corpus file.
type swiftCorpusStatus int

const (
	// swiftCorpusClean means the file must parse with HasError() == false.
	// A file in this state that starts reporting an error is a regression.
	swiftCorpusClean swiftCorpusStatus = iota
	// swiftCorpusKnownFailing means the file currently reports a parse
	// error from a known, tracked cause. A file in this state that starts
	// parsing cleanly means the underlying bug got fixed — the test forces
	// a ratchet: update the row to swiftCorpusClean.
	swiftCorpusKnownFailing
)

// swiftCorpusExpectation is one row of the corpus ratchet table.
type swiftCorpusExpectation struct {
	status swiftCorpusStatus
	// issue names the open GitHub issue(s) whose construct explains the
	// failure, for example "#558". Empty for clean rows. For a failure
	// that matches no open issue, this holds a "new:" prefixed note
	// describing the construct instead of an issue number.
	issue string
}

// swiftCorpusExpectations is the ratchet table for
// grammars/testdata/swift_corpus. Every *.swift file in that directory must
// have exactly one row here; TestSwiftCorpusManifestComplete enforces that.
//
// Populated by running gotreesitter's Swift grammar against each corpus file
// at the branch point (main @ 96671b92, before PRs #566-#571 land) and, for
// every failure, locating the first ERROR/MISSING node and matching its
// construct against the open issue that describes it.
//
// Ratcheted forward after #566, #567, #568, #569, #570, and #571 merged:
// swift-algorithms_AdjacentPairsTests.swift and swift-algorithms_Windows.swift
// now parse cleanly.
var swiftCorpusExpectations = map[string]swiftCorpusExpectation{
	"stdlib_ASCII.swift": {
		status: swiftCorpusClean,
	},
	"stdlib_Collection.swift": {
		status: swiftCorpusKnownFailing,
		// An embedded feature flag in a condition: #if !$Embedded.
		issue: "#575",
	},
	"stdlib_CollectionAlgorithms.swift": {
		status: swiftCorpusClean,
	},
	"stdlib_FloatingPointToString.swift": {
		status: swiftCorpusKnownFailing,
		// An integer as a generic argument: _InlineArray<100, UInt16>.
		issue: "#576",
	},
	"stdlib_Optional.swift": {
		status: swiftCorpusKnownFailing,
		// A modifier word as the operand of consume: consume optional.
		issue: "#577",
	},
	"stdlib_Repeat.swift": {
		status: swiftCorpusClean,
	},
	"stdlib_Stride.swift": {
		status: swiftCorpusClean,
	},
	"swift-algorithms_AdjacentPairsTests.swift": {
		status: swiftCorpusClean,
		// Ratcheted after #559 and #561 merged: the triple-nested generic
		// `IndexValidator<AdjacentPairsCollection<Range<Int>>>()` on line 73
		// (issue #559, fixed by #567) and the `for n in 4...100 { }` loops
		// on lines 37 and 66 each followed by another test method inside
		// the class body (issue #561, fixed by #570) both now parse clean.
	},
	"swift-algorithms_Chunked.swift": {
		status: swiftCorpusClean,
	},
	"swift-algorithms_FlattenCollection.swift": {
		status: swiftCorpusClean,
	},
	"swift-algorithms_Stride.swift": {
		status: swiftCorpusClean,
	},
	"swift-algorithms_Windows.swift": {
		status: swiftCorpusClean,
		// Ratcheted after #560 (fixed by #569): `index(before:)`'s
		// `if index == endIndex { return Index(...) } else { return
		// Index(...) }`, the verbatim repro #560 quoted for this file, now
		// parses clean.
	},
}

// TestSwiftCorpusManifestComplete ensures every *.swift file under
// testdata/swift_corpus has exactly one row in swiftCorpusExpectations, and
// that no stale rows point at files that no longer exist.
func TestSwiftCorpusManifestComplete(t *testing.T) {
	dir := "testdata/swift_corpus"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}

	var onDisk []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".swift" {
			onDisk = append(onDisk, e.Name())
		}
	}
	sort.Strings(onDisk)

	var expected []string
	for name := range swiftCorpusExpectations {
		expected = append(expected, name)
	}
	sort.Strings(expected)

	onDiskSet := make(map[string]bool, len(onDisk))
	for _, name := range onDisk {
		onDiskSet[name] = true
	}
	for _, name := range expected {
		if !onDiskSet[name] {
			t.Errorf("swiftCorpusExpectations has a row for %q, but that file does not exist under %s", name, dir)
		}
	}

	expectedSet := make(map[string]bool, len(expected))
	for _, name := range expected {
		expectedSet[name] = true
	}
	for _, name := range onDisk {
		if !expectedSet[name] {
			t.Errorf("%s has no row in swiftCorpusExpectations; add one (clean or known_failing)", name)
		}
	}
}

// TestSwiftCorpus parses every file in grammars/testdata/swift_corpus and
// checks the outcome against swiftCorpusExpectations. A "clean" file that
// starts erroring is a regression. A "known_failing" file that starts
// parsing cleanly means the underlying bug got fixed, so the test fails on
// purpose to force the expectations table to ratchet forward.
func TestSwiftCorpus(t *testing.T) {
	dir := "testdata/swift_corpus"
	lang := SwiftLanguage()

	for name, exp := range swiftCorpusExpectations {
		name, exp := name, exp
		t.Run(name, func(t *testing.T) {
			if raceEnabled && exp.status == swiftCorpusKnownFailing {
				t.Skip("known-failing file drives full error recovery; its cost under the race detector exceeds the CI shard budget; the ratchet runs in non-race lanes")
			}
			src, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("reading corpus file: %v", err)
			}

			parser := gotreesitter.NewParser(lang)
			tree, err := parser.Parse(src)
			if err != nil {
				t.Fatalf("parsing corpus file: %v", err)
			}
			defer tree.Release()

			root := tree.RootNode()
			hasErr := root.HasError()

			switch exp.status {
			case swiftCorpusClean:
				if hasErr {
					t.Fatalf("regression: %s now reports a parse error but the expectations table marks it clean; "+
						"first bad node: %s", name, describeFirstSwiftCorpusFailure(root, lang))
				}
			case swiftCorpusKnownFailing:
				if !hasErr {
					t.Fatalf("ratchet needed: %s now parses cleanly, but the expectations table marks it "+
						"known_failing (%s); update its row in swiftCorpusExpectations to swiftCorpusClean", name, exp.issue)
				}
			default:
				t.Fatalf("%s has an unrecognized status", name)
			}
		})
	}
}

// describeFirstSwiftCorpusFailure narrows down from the root to the
// smallest descendant whose subtree still reports an error, then returns a
// short description of that node for failure messages.
func describeFirstSwiftCorpusFailure(root *gotreesitter.Node, lang *gotreesitter.Language) string {
	n := root
	for {
		if n.IsError() || n.IsMissing() {
			break
		}
		var next *gotreesitter.Node
		for i := 0; i < n.ChildCount(); i++ {
			c := n.Child(i)
			if c != nil && c.HasError() {
				next = c
				break
			}
		}
		if next == nil {
			break
		}
		n = next
	}
	return n.Type(lang)
}
