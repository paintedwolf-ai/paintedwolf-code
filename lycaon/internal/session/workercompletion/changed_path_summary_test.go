package workercompletion_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

const (
	// Fixed overhead ceilings above MaxChangedPathSummaryBytes for host-computed
	// path presentations (I1).
	fixedEnvelopeProofOverhead = 1024 // pretty-print indentation + proof_json keys
	fixedDigestOverhead        = 512  // header + labels + group formatting
	fixedKickChangedOverhead   = 256  // backticks, commas, " and N more"
)

func assertSummaryInvariants(t *testing.T, s workercompletion.ChangedPathSummary, inputPaths map[string]struct{}) []byte {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(summary): %v", err)
	}
	if len(raw) > workercompletion.MaxChangedPathSummaryBytes {
		t.Fatalf("serialized summary = %d bytes, exceeds %d", len(raw), workercompletion.MaxChangedPathSummaryBytes)
	}
	if len(s.Groups) > workercompletion.MaxChangedPathGroups {
		t.Fatalf("len(Groups) = %d, exceeds %d", len(s.Groups), workercompletion.MaxChangedPathGroups)
	}
	if len(s.Groups) > 0 {
		rawGroups, err := json.Marshal(s.Groups)
		if err != nil {
			t.Fatalf("json.Marshal(Groups): %v", err)
		}
		if len(rawGroups) > workercompletion.MaxChangedPathSummaryBytes/4 {
			t.Fatalf("serialized groups = %d bytes, exceeds quarter budget %d", len(rawGroups), workercompletion.MaxChangedPathSummaryBytes/4)
		}
	}
	if len(s.Sample) > workercompletion.MaxChangedPathSample {
		t.Fatalf("len(Sample) = %d, exceeds %d", len(s.Sample), workercompletion.MaxChangedPathSample)
	}

	// I3: exact totals.
	groupFiles := 0
	for _, g := range s.Groups {
		groupFiles += g.Files
		if g.InScope < 0 || g.InScope > g.Files {
			t.Fatalf("group %q invalid in_scope=%d files=%d", g.Segment, g.InScope, g.Files)
		}
	}
	if groupFiles+s.GroupsOmittedFiles != s.Files {
		t.Fatalf("I3 violation: sum(Groups.Files)=%d + GroupsOmittedFiles=%d != Files=%d", groupFiles, s.GroupsOmittedFiles, s.Files)
	}
	if len(s.Sample)+s.Omitted != s.Files+s.Directories {
		t.Fatalf("I3 violation: len(Sample)=%d + Omitted=%d != Files+Directories=%d", len(s.Sample), s.Omitted, s.Files+s.Directories)
	}
	if s.Deleted < 0 || s.Deleted > s.Files {
		t.Fatalf("I3 violation: Deleted=%d not in [0, Files=%d]", s.Deleted, s.Files)
	}

	// No truncated paths.
	if inputPaths != nil {
		for _, p := range s.Sample {
			if _, ok := inputPaths[p]; !ok {
				t.Fatalf("sample path %q not an exact input path (possible truncation)", p)
			}
		}
	}
	return raw
}

func TestSummarizeChangedEntries_I1_ByteCeilingProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(42))

	makePath := func(segCount, segLen int, idx int) string {
		if segCount < 1 {
			segCount = 1
		}
		if segLen < 1 {
			segLen = 1
		}
		segs := make([]string, segCount)
		for i := range segCount {
			prefix := fmt.Sprintf("s%d_", (idx+i)%997)
			if len(prefix) >= segLen {
				segs[i] = prefix[:segLen]
			} else {
				segs[i] = prefix + strings.Repeat("a", segLen-len(prefix))
			}
		}
		// Ensure uniqueness using suffix on last segment without exceeding requested length when possible.
		last := fmt.Sprintf("f%d", idx)
		if len(last) < segLen {
			segs[segCount-1] = strings.Repeat("x", segLen-len(last)) + last
		} else {
			segs[segCount-1] = last
		}
		return strings.Join(segs, "/")
	}

	cases := []struct {
		name     string
		count    int
		segCount int
		segLen   int
	}{
		{"single_short", 1, 1, 1},
		{"single_max_4096", 1, 1, 4096},
		{"eight_normal", 8, 3, 12},
		{"twenty_four_normal", 24, 4, 16},
		{"twenty_five_normal", 25, 4, 16},
		{"hundred_long_segments", 100, 2, 600},
		{"hundred_deep_paths", 100, 20, 15},
		{"session_scale_3574", 3574, 5, 18},
		{"ten_thousand_varied", 10000, 4, 24},
		{"hundred_thousand_entries", 100000, 3, 12},
		{"many_oversized_paths", 500, 2, 2048},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := make([]workercompletion.ChangedEntry, 0, tc.count)
			inputSet := make(map[string]struct{}, tc.count)
			kinds := []workercompletion.ChangedEntryKind{
				workercompletion.ChangedEntryKindFile,
				workercompletion.ChangedEntryKindFile,
				workercompletion.ChangedEntryKindFile,
				workercompletion.ChangedEntryKindSymlink,
				workercompletion.ChangedEntryKindDirectory,
			}
			for i := range tc.count {
				sc := tc.segCount
				sl := tc.segLen
				if tc.name == "ten_thousand_varied" {
					sc = 1 + rng.Intn(8)
					sl = 1 + rng.Intn(40)
				}
				p := makePath(sc, sl, i)
				if len(p) > 4096 {
					p = p[:4096]
				}
				inputSet[p] = struct{}{}
				entries = append(entries, workercompletion.ChangedEntry{
					Path:    p,
					Kind:    kinds[i%len(kinds)],
					Deleted: i%7 == 0,
				})
			}

			var suggested []string
			if len(entries) > 0 {
				suggested = []string{entries[len(entries)-1].Path}
			}
			summary := workercompletion.SummarizeChangedEntries(entries, suggested)
			assertSummaryInvariants(t, summary, inputSet)

			// Verify envelope proof_json byte ceiling.
			proof := workercompletion.WorkerCompletionProof{
				Changed:        &summary,
				WorkspaceDirty: true,
			}
			parentProof := workercompletion.ParentProofFrom(proof)
			proofRaw, err := json.MarshalIndent(parentProof, "", "  ")
			if err != nil {
				t.Fatalf("marshal parent proof: %v", err)
			}
			if len(proofRaw) > workercompletion.MaxChangedPathSummaryBytes+fixedEnvelopeProofOverhead {
				t.Fatalf("envelope proof_json = %d bytes, exceeds %d", len(proofRaw), workercompletion.MaxChangedPathSummaryBytes+fixedEnvelopeProofOverhead)
			}

			// Verify digest byte ceiling.
			digest := workercompletion.FormatWorkerDigest("implementer", "worker-1", "open", "done", proof, workercompletion.WorkerCompletionReport{LegStatus: "complete"})
			if len(digest) > workercompletion.MaxChangedPathSummaryBytes+fixedDigestOverhead {
				t.Fatalf("digest = %d bytes, exceeds %d", len(digest), workercompletion.MaxChangedPathSummaryBytes+fixedDigestOverhead)
			}

			// Verify kick changed list byte ceiling.
			var kickBuf strings.Builder
			for i, p := range summary.Sample {
				if i > 0 {
					kickBuf.WriteString(", ")
				}
				kickBuf.WriteByte('`')
				kickBuf.WriteString(p)
				kickBuf.WriteByte('`')
			}
			if summary.Omitted > 0 {
				fmt.Fprintf(&kickBuf, " and %d more", summary.Omitted)
			}
			if kickBuf.Len() > workercompletion.MaxChangedPathSummaryBytes+fixedKickChangedOverhead {
				t.Fatalf("kick changed list = %d bytes, exceeds %d", kickBuf.Len(), workercompletion.MaxChangedPathSummaryBytes+fixedKickChangedOverhead)
			}
		})
	}
}

func TestSummarizeChangedEntries_I2_ConsistentRenamingAndTies(t *testing.T) {
	// Equal-length bijection that reverses alphabetical order to test both
	// no-knowledge and first-occurrence tie-breaking.
	renameSeg := map[string]string{
		".build":        "zbuild",
		"Sources":       "Aources",
		"Tests":         "Zests",
		"Alpha":         "Omega",
		"Beta":          "Gamma",
		"App":           "Xpp",
		"main.swift":    "zain.swift",
		"a.txt":         "z.txt",
		"b.txt":         "y.txt",
		"c.txt":         "x.txt",
		"Package.swift": "Zackage.swift",
	}
	renamePath := func(p string) string {
		parts := strings.Split(p, "/")
		for i, seg := range parts {
			if mapped, ok := renameSeg[seg]; ok {
				parts[i] = mapped
			}
		}
		return strings.Join(parts, "/")
	}

	entries := []workercompletion.ChangedEntry{
		{Path: "Alpha/a.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: "Beta/b.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: ".build/a.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: ".build/b.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: "Sources/App/main.swift", Kind: workercompletion.ChangedEntryKindFile},
		{Path: "Tests/c.txt", Kind: workercompletion.ChangedEntryKindFile, Deleted: true},
		{Path: "Package.swift", Kind: workercompletion.ChangedEntryKindFile},
	}
	suggested := []string{"Sources", "Tests", "Package.swift"}

	renamedEntries := make([]workercompletion.ChangedEntry, len(entries))
	for i, e := range entries {
		renamedEntries[i] = workercompletion.ChangedEntry{
			Path:    renamePath(e.Path),
			Kind:    e.Kind,
			Deleted: e.Deleted,
		}
	}
	renamedSuggested := make([]string, len(suggested))
	for i, s := range suggested {
		renamedSuggested[i] = renamePath(s)
	}

	orig := workercompletion.SummarizeChangedEntries(entries, suggested)
	renamed := workercompletion.SummarizeChangedEntries(renamedEntries, renamedSuggested)

	if orig.Files != renamed.Files || orig.Deleted != renamed.Deleted || orig.Directories != renamed.Directories ||
		orig.GroupsOmitted != renamed.GroupsOmitted || orig.GroupsOmittedFiles != renamed.GroupsOmittedFiles ||
		orig.Omitted != renamed.Omitted {
		t.Fatalf("I2 totals mismatch: orig=%+v renamed=%+v", orig, renamed)
	}

	wantGroups := make([]workercompletion.ChangedPathGroup, len(orig.Groups))
	for i, g := range orig.Groups {
		seg := g.Segment
		if mapped, ok := renameSeg[seg]; ok {
			seg = mapped
		}
		wantGroups[i] = workercompletion.ChangedPathGroup{
			Segment: seg,
			Files:   g.Files,
			InScope: g.InScope,
		}
	}
	if !reflect.DeepEqual(renamed.Groups, wantGroups) {
		t.Fatalf("I2 groups mismatch:\ngot:  %+v\nwant: %+v", renamed.Groups, wantGroups)
	}

	wantSample := make([]string, len(orig.Sample))
	for i, p := range orig.Sample {
		wantSample[i] = renamePath(p)
	}
	if !reflect.DeepEqual(renamed.Sample, wantSample) {
		t.Fatalf("I2 sample mismatch:\ngot:  %v\nwant: %v", renamed.Sample, wantSample)
	}

	// Verify equal-size tie breaking by first occurrence:
	// Alpha (1 file) appeared before Beta (1 file) before Sources (1 file) before Tests (1 file) before "." (1 file).
	// Even though "Omega" > "Gamma" > "Aources" alphabetically, renamed order stays Omega, Gamma, Aources, Zests, "."!
	if orig.Groups[1].Segment != "Alpha" || orig.Groups[2].Segment != "Beta" {
		t.Fatalf("expected Alpha before Beta by first occurrence, got %+v", orig.Groups)
	}
	if renamed.Groups[1].Segment != "Omega" || renamed.Groups[2].Segment != "Gamma" {
		t.Fatalf("expected Omega before Gamma by first occurrence, got %+v", renamed.Groups)
	}
}

func TestSummarizeChangedEntries_I2_EscapingCostChangingRenames(t *testing.T) {
	// Per Decision 001: renaming characters to JSON-escaped characters (e.g. quotes/backslashes)
	// increases JSON-encoded length even when raw byte length is identical.
	// Semantic totals must remain exact and the wire ceiling must still hold.
	const count = 20
	plain := make([]workercompletion.ChangedEntry, count)
	escaped := make([]workercompletion.ChangedEntry, count)
	for i := range count {
		plain[i] = workercompletion.ChangedEntry{
			Path: fmt.Sprintf("dir/%s_%02d.txt", strings.Repeat("a", 180), i),
			Kind: workercompletion.ChangedEntryKindFile,
		}
		// Replace every 'a' with '"' (same raw length 180, double JSON length 360!).
		escaped[i] = workercompletion.ChangedEntry{
			Path: fmt.Sprintf("dir/%s_%02d.txt", strings.Repeat(`"`, 180), i),
			Kind: workercompletion.ChangedEntryKindFile,
		}
	}

	sPlain := workercompletion.SummarizeChangedEntries(plain, nil)
	sEscaped := workercompletion.SummarizeChangedEntries(escaped, nil)

	assertSummaryInvariants(t, sPlain, nil)
	assertSummaryInvariants(t, sEscaped, nil)

	if sPlain.Files != count || sEscaped.Files != count {
		t.Fatalf("Files mismatch: plain=%d escaped=%d want=%d", sPlain.Files, sEscaped.Files, count)
	}
	if len(sEscaped.Sample) >= len(sPlain.Sample) {
		t.Fatalf("expected escaped quotes to fit fewer samples within 4096-byte JSON budget: plain=%d escaped=%d", len(sPlain.Sample), len(sEscaped.Sample))
	}
}

func TestSummarizeChangedEntries_I3_ThirteenFoldersUnderTwelveGroupCap(t *testing.T) {
	entries := make([]workercompletion.ChangedEntry, 13)
	for i := range 13 {
		entries[i] = workercompletion.ChangedEntry{
			Path: fmt.Sprintf("folder%02d/file.txt", i),
			Kind: workercompletion.ChangedEntryKindFile,
		}
	}
	s := workercompletion.SummarizeChangedEntries(entries, nil)
	assertSummaryInvariants(t, s, nil)
	if s.Files != 13 || len(s.Groups) != 12 || s.GroupsOmitted != 1 || s.GroupsOmittedFiles != 1 {
		t.Fatalf("13 folders summary = %+v, want Files=13 len(Groups)=12 GroupsOmitted=1 GroupsOmittedFiles=1", s)
	}
}

func TestSummarizeChangedEntries_KindsAndDescendantDirectories(t *testing.T) {
	dirSummary := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{
		{Path: "d", Kind: workercompletion.ChangedEntryKindDirectory},
	}, nil)
	fileSummary := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{
		{Path: "d", Kind: workercompletion.ChangedEntryKindFile},
	}, nil)
	if reflect.DeepEqual(dirSummary, fileSummary) {
		t.Fatalf("directory 'd' and file 'd' produced identical summaries: %+v", dirSummary)
	}
	if dirSummary.Files != 0 || dirSummary.Directories != 1 || len(dirSummary.Groups) != 0 {
		t.Fatalf("dir 'd' summary = %+v", dirSummary)
	}
	if fileSummary.Files != 1 || fileSummary.Directories != 0 || len(fileSummary.Groups) != 1 || fileSummary.Groups[0].Segment != "." {
		t.Fatalf("file 'd' summary = %+v", fileSummary)
	}

	nested := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{
		{Path: "a", Kind: workercompletion.ChangedEntryKindDirectory},
		{Path: "a/b", Kind: workercompletion.ChangedEntryKindDirectory},
		{Path: "a/b/c.txt", Kind: workercompletion.ChangedEntryKindFile},
		{Path: "e", Kind: workercompletion.ChangedEntryKindDirectory},
	}, nil)
	assertSummaryInvariants(t, nested, nil)
	if nested.Files != 1 || nested.Directories != 1 || nested.Deleted != 0 {
		t.Fatalf("nested summary = %+v, want 1 file, 1 directory", nested)
	}
	if !reflect.DeepEqual(nested.Sample, []string{"a/b/c.txt", "e"}) {
		t.Fatalf("nested sample = %v, want [a/b/c.txt e]", nested.Sample)
	}
}

func TestSummarizeChangedEntries_InScopeFirstAndSession3574(t *testing.T) {
	entries := make([]workercompletion.ChangedEntry, 0, 3574)
	// Parent directory entry that has descendants (should not be counted).
	entries = append(entries, workercompletion.ChangedEntry{
		Path: ".build",
		Kind: workercompletion.ChangedEntryKindDirectory,
	})
	// 3,565 build output files placed BEFORE the in-scope files.
	for i := range 3565 {
		entries = append(entries, workercompletion.ChangedEntry{
			Path: fmt.Sprintf(".build/arm64-apple-macosx/debug/Obj%04d.o", i),
			Kind: workercompletion.ChangedEntryKindFile,
		})
	}
	inScope := []string{
		"Sources/App/Main.swift",
		"Sources/App/Router.swift",
		"Sources/Core/Model.swift",
		"Sources/Core/Store.swift",
		"Sources/Core/Sync.swift",
		"Sources/Core/View.swift",
		"Tests/AppTests/RouterTests.swift",
		"Package.swift",
	}
	for _, p := range inScope {
		entries = append(entries, workercompletion.ChangedEntry{
			Path: p,
			Kind: workercompletion.ChangedEntryKindFile,
		})
	}

	suggested := []string{"Sources", "Tests", "Package.swift"}
	s := workercompletion.SummarizeChangedEntries(entries, suggested)
	assertSummaryInvariants(t, s, nil)

	if s.Files != 3573 || s.Deleted != 0 || s.Directories != 0 {
		t.Fatalf("totals = (files=%d, deleted=%d, dirs=%d), want (3573, 0, 0)", s.Files, s.Deleted, s.Directories)
	}
	if len(s.Groups) != 4 {
		t.Fatalf("groups = %+v, want 4 groups", s.Groups)
	}
	wantGroups := []workercompletion.ChangedPathGroup{
		{Segment: ".build", Files: 3565, InScope: 0},
		{Segment: "Sources", Files: 6, InScope: 6},
		{Segment: "Tests", Files: 1, InScope: 1},
		{Segment: ".", Files: 1, InScope: 1},
	}
	if !reflect.DeepEqual(s.Groups, wantGroups) {
		t.Fatalf("groups = %+v, want %+v", s.Groups, wantGroups)
	}
	if len(s.Sample) != 24 || s.Omitted != 3549 {
		t.Fatalf("sample len=%d omitted=%d, want 24 and 3549", len(s.Sample), s.Omitted)
	}
	if !reflect.DeepEqual(s.Sample[:8], inScope) {
		t.Fatalf("first 8 sample entries = %v, want exact in-scope list %v", s.Sample[:8], inScope)
	}
}

func TestSummarizeChangedEntries_SinglePathLongerThanBudget(t *testing.T) {
	huge := strings.Repeat("a", workercompletion.MaxChangedPathSummaryBytes+100)
	s := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{
		{Path: huge, Kind: workercompletion.ChangedEntryKindFile},
	}, []string{huge})
	assertSummaryInvariants(t, s, map[string]struct{}{huge: {}})
	if len(s.Sample) != 0 || s.Omitted != 1 || s.Files != 1 {
		t.Fatalf("single huge path summary = %+v, want empty sample, Omitted=1, Files=1", s)
	}
}

func TestBoundReportFilesModified_ExactOmittedAndCeiling(t *testing.T) {
	paths := make([]string, 40)
	for i := range 40 {
		paths[i] = fmt.Sprintf("pkg/file_%02d.go", i)
	}
	kept, omitted := workercompletion.BoundReportFilesModified(paths, 0)
	if len(kept) != workercompletion.MaxChangedPathSample || omitted != 16 {
		t.Fatalf("kept=%d omitted=%d, want 24 and 16", len(kept), omitted)
	}
	// Idempotent on second call.
	kept2, omitted2 := workercompletion.BoundReportFilesModified(kept, omitted)
	if !reflect.DeepEqual(kept, kept2) || omitted2 != omitted {
		t.Fatalf("not idempotent: kept2=%d omitted2=%d", len(kept2), omitted2)
	}

	// Single oversized path.
	huge := strings.Repeat("z", workercompletion.MaxChangedPathSummaryBytes+50)
	keptHuge, omittedHuge := workercompletion.BoundReportFilesModified([]string{huge}, 0)
	if len(keptHuge) != 0 || omittedHuge != 1 {
		t.Fatalf("huge path: kept=%v omitted=%d, want empty and 1", keptHuge, omittedHuge)
	}
}

func TestSummarizePartialChangedPaths_PreservesTotalAndI3(t *testing.T) {
	// 1 shown + 2 omitted -> Files=3, Groups=[pkg:1], GroupsOmitted=1, GroupsOmittedFiles=2.
	s := workercompletion.SummarizePartialChangedPaths([]string{"pkg/a.go"}, 2)
	assertSummaryInvariants(t, s, map[string]struct{}{"pkg/a.go": {}})
	if s.Files != 3 || len(s.Groups) != 1 || s.Groups[0].Files != 1 || s.GroupsOmitted != 1 || s.GroupsOmittedFiles != 2 || s.Omitted != 2 {
		t.Fatalf("partial(1, 2) = %+v", s)
	}

	// All paths omitted (0 shown + 5 omitted) -> non-empty, exact totals.
	allOmitted := workercompletion.SummarizePartialChangedPaths(nil, 5)
	if allOmitted.Empty() {
		t.Fatal("all-omitted summary must not be empty")
	}
	assertSummaryInvariants(t, allOmitted, nil)
	if allOmitted.Files != 5 || len(allOmitted.Groups) != 0 || allOmitted.GroupsOmitted != 1 || allOmitted.GroupsOmittedFiles != 5 || allOmitted.Omitted != 5 {
		t.Fatalf("partial(0, 5) = %+v", allOmitted)
	}

	// Near-ceiling payload with large omitted count stays <= MaxChangedPathSummaryBytes.
	nearCeiling := make([]string, 24)
	inputSet := make(map[string]struct{}, 24)
	for i := range nearCeiling {
		p := fmt.Sprintf("dir/%s_%02d.go", strings.Repeat("a", 190), i)
		nearCeiling[i] = p
		inputSet[p] = struct{}{}
	}
	big := workercompletion.SummarizePartialChangedPaths(nearCeiling, 100000)
	assertSummaryInvariants(t, big, inputSet)
	if big.Files != 100024 {
		t.Fatalf("Files = %d, want 100024", big.Files)
	}
}

func TestSummarizeChangedEntries_ScopeMatchingAgreesWithPathglobCovers(t *testing.T) {
	patterns := []string{"Sources", "Tests/**", "Package.swift", "internal/*/api.go"}
	paths := []string{
		"Sources/App/Main.swift",
		"Tests/Unit/FooTests.swift",
		"Package.swift",
		"internal/auth/api.go",
		"internal/auth/sub/api.go",
		".build/debug/app.o",
	}
	entries := make([]workercompletion.ChangedEntry, len(paths))
	wantInScope := 0
	for i, p := range paths {
		entries[i] = workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile}
		for _, pat := range patterns {
			if pathglob.Covers(pat, p) {
				wantInScope++
				break
			}
		}
	}
	s := workercompletion.SummarizeChangedEntries(entries, patterns)
	assertSummaryInvariants(t, s, nil)
	gotInScope := 0
	for _, g := range s.Groups {
		gotInScope += g.InScope
	}
	if gotInScope != wantInScope {
		t.Fatalf("in-scope count = %d, pathglob.Covers count = %d (summary=%+v)", gotInScope, wantInScope, s)
	}
}
