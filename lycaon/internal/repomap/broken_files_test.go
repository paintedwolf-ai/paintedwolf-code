package repomap_test

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// textEdit replaces cut bytes at a position.
type textEdit struct {
	at, cut int
	put     string
}

// breaks are the edits that leave a file as it is between two keystrokes: half
// a line, an open string, an open argument list, an open block, and a closing
// bracket that is missing.
func breaks(src string) []textEdit {
	var out []textEdit
	start := 0
	for line := range strings.Lines(src) {
		text := strings.TrimRight(line, "\n")
		end := start + len(text)
		if half := len(strings.TrimSpace(text)) / 2; half > 0 {
			out = append(out, textEdit{end - half, half, ""})
		}
		for _, open := range []string{"\nx = \"abc", "\nrun(value, ", "\nif (x) {"} {
			out = append(out, textEdit{end, 0, open})
		}
		start += len(line)
	}
	for i := range len(src) {
		if strings.IndexByte(")]}", src[i]) >= 0 {
			out = append(out, textEdit{i, 1, ""})
		}
	}
	return out
}

func apply(src string, edits []textEdit) string {
	var out strings.Builder
	from := 0
	for _, e := range edits {
		out.WriteString(src[from:e.at] + e.put)
		from = e.at + e.cut
	}
	return out.String() + src[from:]
}

// moved is where start stands after the edits, if none of them touches the
// text from start to end.
func moved(edits []textEdit, start, end uint32) (uint32, bool) {
	at := int(start)
	for _, e := range edits {
		switch {
		case e.at+e.cut < int(start):
			at += len(e.put) - e.cut
		case e.at <= int(end):
			return 0, false
		}
	}
	return uint32(at), true
}

type place struct {
	name string
	at   uint32
}

func definitionsAt(tags []gotreesitter.Tag) map[place]gotreesitter.Tag {
	out := map[place]gotreesitter.Tag{}
	for _, tag := range tags {
		if strings.HasPrefix(tag.Kind, "definition.") {
			out[place{tag.Name, tag.NameRange.StartByte}] = tag
		}
	}
	return out
}

// fieldName is the label of a child in a query.
var fieldName = regexp.MustCompile(`\b[a-z_]+: `)

// The correct file says what is true of the broken one. A definition that the
// tree still holds counts when no edit touched its header, also where recovery
// dropped the field names, and a name that the correct file does not have never
// counts.
func TestBrokenFilesKeepTrueNames(t *testing.T) {
	for _, fx := range languageFixtures {
		t.Run(fx.lang, func(t *testing.T) {
			entry := filekind.Detect(t.Context(), filekind.DetectReq{Filename: fx.filename, HeadSample: []byte(fx.src), Mode: filekind.DepthDeep}).Grammar
			query := grammars.ResolveTagsQuery(*entry)
			tagger, err := gotreesitter.NewTagger(entry.Language(), query)
			testutil.FailErr(t, "compile query", err)
			unnamed, err := gotreesitter.NewTagger(entry.Language(), fieldName.ReplaceAllString(query, ""))
			testutil.FailErr(t, "compile query without field names", err)
			read := func(text string) (found, counted map[place]gotreesitter.Tag, broken bool) {
				tree, err := tsparse.Parse(t.Context(), entry.Language(), []byte(text), tsparse.Analysis)
				testutil.FailErr(t, "parse", err)
				defer tree.Release()
				facts, err := repomap.AnalyzeTree(t.Context(), *entry, tree, repomap.DefinitionFacts)
				testutil.FailErr(t, "read definitions", err)
				found = definitionsAt(tagger.TagTree(tree))
				if tree.RootNode().HasErrorOrMissing() {
					maps.Copy(found, definitionsAt(unnamed.TagTree(tree)))
				}
				return found, definitionsAt(facts.Tags), tree.RootNode().HasErrorOrMissing()
			}
			clean, _, broken := read(fx.src)
			if broken {
				t.Fatal("the fixture must parse")
			}
			single := breaks(fx.src)
			var cases [][]textEdit
			for i, e := range single {
				cases = append(cases, []textEdit{e})
				other := single[(i+len(single)/2)%len(single)]
				pair := []textEdit{e, other}
				slices.SortFunc(pair, func(a, b textEdit) int { return cmp.Compare(a.at, b.at) })
				if pair[0].at+pair[0].cut < pair[1].at {
					cases = append(cases, pair)
				}
			}
			for _, edits := range cases {
				text := apply(fx.src, edits)
				found, counted, broken := read(text)
				if !broken {
					continue
				}
				truth := map[place]bool{}
				for at, tag := range clean {
					if to, ok := moved(edits, tag.NameRange.StartByte, tag.NameRange.EndByte); ok {
						truth[place{at.name, to}] = true
					}
					header := tag.NameRange.EndByte + uint32(len(strings.SplitN(fx.src[tag.NameRange.EndByte:], "\n", 2)[0]))
					start, whole := moved(edits, tag.Range.StartByte, header)
					now := place{at.name, start + tag.NameRange.StartByte - tag.Range.StartByte}
					if same, ok := found[now]; whole && ok && same.Range.StartByte == start && counted[now].Name == "" {
						t.Errorf("%q does not count in\n%s", at.name, text)
					}
				}
				for at, tag := range counted {
					if !truth[at] && !written(edits, tag) {
						t.Errorf("%q counts at %d in\n%s", at.name, at.at, text)
					}
				}
			}
		})
	}
}

// written reports a name in the broken text that an edit wrote or cut. A cut
// between a definition's start and its name also makes the text say something
// new: a Scheme define then names the next list.
func written(edits []textEdit, tag gotreesitter.Tag) bool {
	shift := 0
	for _, e := range edits {
		start := e.at + shift
		from := int(tag.NameRange.StartByte)
		if e.cut > 0 {
			from = int(tag.Range.StartByte)
		}
		if int(tag.NameRange.EndByte) >= start && from <= start+len(e.put) {
			return true
		}
		shift += len(e.put) - e.cut
	}
	return false
}
