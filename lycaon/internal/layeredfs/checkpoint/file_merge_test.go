package checkpoint

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func held(body string) FileVersion { return FileVersion{Exists: true, Body: []byte(body)} }

// Whatever a file was, became in the project and became in the result, the merge
// that judges it and the promotion that lands it agree on what is left.
func TestPromotionLandsWhatMergeFileSays(t *testing.T) {
	versions := []FileVersion{
		{}, held(""), held("one\ntwo\nthree\nfour\nfive\n"), held("zero\none\ntwo\nthree\nfour\nfive\n"),
		held("one\ntwo\nthree\nfour\nFIVE\n"), held("one\ntwo\nthree\n"), held("one\r\ntwo\r\nthree\r\nfour\r\nfive\r\n"),
		held("\xef\xbb\xbfone\ntwo\nthree\nfour\nfive\n"), held("one\ntwo\nthree\nfour\nfive"), held("\x00\x01one\ntwo\n"),
		{Exists: true, Body: testutil.EncodeTextFixture(t, "one\ntwo\nthree\nfour\nfive\n", "utf-16le-bom")},
	}
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	at := layeredfs.QualifiedPath{RootID: "primary", Rel: "file.txt"}
	project := t.TempDir()
	file := filepath.Join(project, at.Rel)
	stored := func(v FileVersion) (kind layeredfs.EntryKind, sha string) {
		if !v.Exists {
			return layeredfs.EntryAbsent, ""
		}
		sha, _, err := store.WriteBlobBytes(v.Body)
		testutil.FailErr(t, "store version", err)
		return layeredfs.EntryRegular, sha
	}
	seen := map[ConflictKind]int{}
	for b, base := range versions {
		for w, worker := range versions {
			if worker.Equal(base) {
				continue
			}
			entry := ManifestEntry{Path: at, Deleted: !worker.Exists}
			entry.Base.Path, entry.Base.Size = at, int64(len(base.Body))
			entry.Base.Kind, entry.Base.SHA256 = stored(base)
			entry.Kind, entry.Final.SHA256 = stored(worker)
			entry.Final.Size, entry.Final.Mode = int64(len(worker.Body)), 0o644
			result := fmt.Sprintf("cp-%d-%d", b, w)
			testutil.FailErr(t, "stage result", store.stageManifest(Manifest{CheckpointID: result, FormatVersion: FormatVersion, Entries: []ManifestEntry{entry}}, nil))
			testutil.FailErr(t, "store result", store.commitManifestAndLatest(result))
			for p, target := range versions {
				name := fmt.Sprintf("base %d, project %d, result %d", b, p, w)
				testutil.FailErr(t, "clear", os.RemoveAll(file))
				if target.Exists {
					testutil.FailErr(t, "write project", os.WriteFile(file, target.Body, 0o644))
				}
				promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": project}, PrimaryRoot: "primary"})
				testutil.FailErr(t, "promoter", err)
				preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: result})
				testutil.FailErr(t, "preview "+name, err)
				merge := MergeFile(base, target, worker)
				seen[merge.Conflict]++
				if merge.Conflict != "" {
					if len(preview.Conflicts) != 1 || preview.Conflicts[0].Kind != merge.Conflict {
						t.Errorf("%s: merges as %q and lands as %+v", name, merge.Conflict, preview)
					}
					continue
				}
				left := target
				for _, change := range preview.PlannedChanges {
					left = FileVersion{Exists: change.Action != ActionDelete, Body: change.MergedBytes}
				}
				if len(preview.Conflicts) > 0 || !left.Equal(merge.Result) {
					t.Errorf("%s: merges to %+v and lands as %+v", name, merge.Result, preview)
				}
			}
		}
	}
	for _, kind := range []ConflictKind{"", ConflictContentOverlap, ConflictModifyDelete, ConflictAddAddDifference, ConflictNotText, ConflictEncodingChanged} {
		if seen[kind] == 0 {
			t.Errorf("no case ended as %q", kind)
		}
	}
}

// Changes to different lines keep the file's encoding, one byte-order mark and
// every line ending.
func TestMergedTextKeepsHowTheFileIsStored(t *testing.T) {
	const base, project, worker, both = "one\r\ntwo\nthree\r\nfour\n", "ONE\r\ntwo\nthree\r\nfour\n", "one\r\ntwo\nthree\r\nfour\nfive", "ONE\r\ntwo\nthree\r\nfour\nfive"
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		as := func(text string) FileVersion {
			return FileVersion{Exists: true, Body: testutil.EncodeTextFixture(t, text, encoding)}
		}
		if got := MergeFile(as(base), as(project), as(worker)); !got.Result.Equal(as(both)) {
			t.Errorf("%s: %+v, want %q", encoding, got, as(both).Body)
		}
	}
}

// Of any two changes to a text, which side is the project's does not decide
// whether they merge or to what, and each hunk quotes the project's own lines.
func TestMergingIsTheSameFromEitherSide(t *testing.T) {
	rng := rand.New(rand.NewPCG(4, 11))
	clean, conflicts := 0, 0
	for range 4000 {
		base := make([]string, rng.IntN(9))
		for i := range base {
			base[i] = string(rune('a'+rng.IntN(5))) + "\n"
		}
		edited := func() FileVersion {
			lines := slices.Clone(base)
			for range rng.IntN(3) {
				at := rng.IntN(len(lines) + 1)
				lines = slices.Replace(lines, at, min(len(lines), at+rng.IntN(3)), slices.Repeat([]string{string(rune('a'+rng.IntN(8))) + "\n"}, rng.IntN(3))...)
			}
			return held(strings.Join(lines, ""))
		}
		from, ours, theirs := held(strings.Join(base, "")), edited(), edited()
		one, other := MergeFile(from, ours, theirs), MergeFile(from, theirs, ours)
		if one.Conflict != other.Conflict || !one.Result.Equal(other.Result) {
			t.Fatalf("base %q, %q, %q: %+v from one side and %+v from the other", from.Body, ours.Body, theirs.Body, one, other)
		}
		if one.Conflict == "" {
			clean++
			continue
		}
		conflicts++
		project, shown := splitLinesKeepTerm(string(ours.Body)), 0
		var keep []LineReplacement
		for _, hunk := range one.Hunks {
			if hunk.StartLine <= shown || hunk.EndLine < hunk.StartLine ||
				len(project) > 0 && strings.Join(project[hunk.StartLine-1:hunk.EndLine], "") != hunk.Target {
				t.Fatalf("base %q, %q, %q: hunks %+v do not quote the project's lines once", from.Body, ours.Body, theirs.Body, one.Hunks)
			}
			shown = hunk.EndLine
			keep = append(keep, LineReplacement{StartLine: hunk.StartLine, EndLine: hunk.EndLine, Content: hunk.Worker})
		}
		// Taking the result's side of every hunk leaves nothing undecided.
		if _, err := ResolveFile(from, ours, theirs, keep); err != nil {
			t.Fatalf("base %q, %q, %q: hunks %+v: %v", from.Body, ours.Body, theirs.Body, one.Hunks, err)
		}
		for i := range keep {
			if _, err := ResolveFile(from, ours, theirs, slices.Delete(slices.Clone(keep), i, i+1)); !errors.Is(err, ErrUnresolvedLines) {
				t.Fatalf("base %q, %q, %q: hunk %d of %+v is left out: %v", from.Body, ours.Body, theirs.Body, i, one.Hunks, err)
			}
		}
	}
	if clean < 100 || conflicts < 100 {
		t.Fatalf("%d clean merges and %d conflicts leave a side untested", clean, conflicts)
	}
}

// Deciding the overlapping lines keeps what the result changed elsewhere, and
// the line endings around them.
func TestDecidedLinesKeepTheResultsOtherChanges(t *testing.T) {
	base := held("one\r\ntwo\r\nthree\r\nfour\r\nfive\r\n")
	project := held("one\r\nTWO\r\nthree\r\nfour\r\nfive\r\n")
	worker := held("zero\r\none\r\n2\r\nthree\r\nfour\r\n")
	got, err := ResolveFile(base, project, worker, []LineReplacement{{StartLine: 2, EndLine: 2, Content: "two and\n2"}})
	testutil.FailErr(t, "resolve", err)
	if want := "zero\r\none\r\ntwo and\r\n2\r\nthree\r\nfour\r\n"; string(got) != want {
		t.Fatalf("resolved %q, want %q", got, want)
	}
	for _, lines := range [][]LineReplacement{
		{{StartLine: 0, EndLine: 1}}, {{StartLine: 6, EndLine: 6}}, {{StartLine: 2, EndLine: 9}},
		{{StartLine: 1, EndLine: 2}, {StartLine: 2, EndLine: 3}},
	} {
		if _, err := ResolveFile(base, project, worker, lines); err == nil {
			t.Errorf("%+v was accepted", lines)
		}
	}
}

// Comparing texts too long to align exactly still says how to get from one to
// the other, and finds the few lines that changed.
func TestLongTextsAreComparedWithinBounds(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 1))
	base := make([]string, 30_000)
	for i := range base {
		base[i] = fmt.Sprintf("line %d\n", i%20_000)
	}
	mod := slices.Clone(base)
	for i := 100; i < len(mod); i += 3000 {
		mod[i] = "changed\n"
	}
	shuffled := slices.Clone(base)
	rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	for name, to := range map[string][]string{"few changes": mod, "another order": shuffled, "nothing shared": slices.Repeat([]string{"x\n"}, 9000)} {
		edits := diffLines(base, to)
		if got := editedLines(base, edits, 0, len(base)); !slices.Equal(got, to) {
			t.Errorf("%s: the edits do not lead to the text", name)
		}
		if name == "few changes" && len(edits) != 10 {
			t.Errorf("%d edits for 10 changed lines", len(edits))
		}
	}
	ours, theirs := slices.Clone(mod), slices.Clone(base)
	theirs[1] = "worker\n"
	merge := MergeFile(held(strings.Join(base, "")), held(strings.Join(ours, "")), held(strings.Join(theirs, "")))
	ours[1] = "worker\n"
	if !bytes.Equal(merge.Result.Body, []byte(strings.Join(ours, ""))) {
		t.Errorf("a long text did not merge: %s", merge.Conflict)
	}
}

// A text in an encoding that does not say itself merges by its lines. Text in
// another encoding never stands beside it in one file.
func TestLinesOfAnUnknownEncodingMergeAsStored(t *testing.T) {
	base, project, worker := held("caf\xe9\r\ntwo\nthree\nfour\n"), held("caf\xe9\r\nTWO\nthree\nfour\n"), held("caf\xe9\r\ntwo\nthree\nfour\nna\xefve\n")
	if got := MergeFile(base, project, worker); !got.Result.Equal(held("caf\xe9\r\nTWO\nthree\nfour\nna\xefve\n")) {
		t.Errorf("separate changes merge to %+v", got)
	}
	if got := MergeFile(base, project, held("caf\u00e9\r\ntwo\nthree\nfour\nfive\n")); got.Conflict != ConflictEncodingChanged {
		t.Errorf("two encodings merge to %+v", got)
	}
	decide := func(content string) ([]byte, error) {
		return ResolveFile(base, project, held("caf\xe9\r\n2\nthree\nfour\n"), []LineReplacement{{StartLine: 2, EndLine: 2, Content: content}})
	}
	if got, err := decide("both"); err != nil || string(got) != "caf\xe9\r\nboth\nthree\nfour\n" {
		t.Errorf("decided %q, %v", got, err)
	}
	if got, err := decide("\u00e9"); err == nil {
		t.Errorf("text of another encoding was written: %q", got)
	}
}

// A UTF-16 character can hold the byte of a line feed.
func TestWideCharactersAreNotCutIntoLines(t *testing.T) {
	const base, project, worker, both = "\u0a0a\u0a05\n\u050a two\nthree\n", "\u0a0a\u0a05\n\u050a TWO\nthree\n", "\u0a0a\u0a05\n\u050a two\nthree\n\u0a0a\n", "\u0a0a\u0a05\n\u050a TWO\nthree\n\u0a0a\n"
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		as := func(text string) FileVersion {
			return FileVersion{Exists: true, Body: testutil.EncodeTextFixture(t, text, encoding)}
		}
		if got := MergeFile(as(base), as(project), as(worker)); !got.Result.Equal(as(both)) {
			t.Errorf("%s: %+v, want %q", encoding, got, as(both).Body)
		}
	}
}

// Each decision replaces the lines it names, whatever the order they come in.
// A change of the worker that they cover in part is not dropped unsaid.
func TestDecisionsNameTheLinesTheyReplace(t *testing.T) {
	base := held("1\n2\n3\n4\n5\n6\n7\n8\n")
	project := held("1\nP\n3\n4\n5\n6\n7\n8\n")
	worker := held("1\nW\n3\n4\nfive\nsix\n7\n8\n")
	got, err := ResolveFile(base, project, worker, []LineReplacement{{StartLine: 8, EndLine: 8, Content: "eight"}, {StartLine: 2, EndLine: 2, Content: "a\nb"}})
	testutil.FailErr(t, "resolve", err)
	if want := "1\na\nb\n3\n4\nfive\nsix\n7\neight\n"; string(got) != want {
		t.Errorf("resolved %q, want %q", got, want)
	}
	if got, err := ResolveFile(base, project, worker, []LineReplacement{{StartLine: 2, EndLine: 2, Content: "a"}, {StartLine: 5, EndLine: 5, Content: "V"}}); !errors.Is(err, ErrUnresolvedLines) {
		t.Errorf("the worker's line 6 was dropped: %q, %v", got, err)
	}
	if got, err := ResolveFile(base, project, worker, []LineReplacement{{StartLine: 2, EndLine: 2, Content: "a"}, {StartLine: 5, EndLine: 6, Content: ""}}); err != nil || string(got) != "1\na\n3\n4\n7\n8\n" {
		t.Errorf("resolved %q, %v", got, err)
	}
}

// A file that conflicts in every other line names each of them once.
func TestManyConflictsEachNameTheirLine(t *testing.T) {
	const pairs = 20_000
	side := func(name string) FileVersion {
		var text strings.Builder
		for i := range pairs {
			fmt.Fprintf(&text, "kept %d\n%s %d\n", i, name, i)
		}
		return held(text.String())
	}
	base, project, worker := side("base"), side("project"), side("worker")
	hunks := MergeFile(base, project, worker).Hunks
	if len(hunks) != pairs {
		t.Fatalf("%d hunks for %d conflicts", len(hunks), pairs)
	}
	decided := make([]LineReplacement, pairs)
	for i, hunk := range hunks {
		if hunk.StartLine != 2*i+2 || hunk.EndLine != hunk.StartLine {
			t.Fatalf("conflict %d is shown at lines %d-%d", i, hunk.StartLine, hunk.EndLine)
		}
		decided[i] = LineReplacement{StartLine: hunk.StartLine, EndLine: hunk.EndLine, Content: hunk.Worker}
	}
	got, err := ResolveFile(base, project, worker, decided)
	testutil.FailErr(t, "decide every conflict", err)
	if !bytes.Equal(got, worker.Body) {
		t.Fatal("taking the worker's side everywhere does not give the worker's file")
	}
}
