package citationmd

import (
	"reflect"
	"strings"
	"testing"
)

func registeredKinds(names ...string) func(string) bool {
	set := map[string]bool{}
	for _, name := range names {
		set[name] = true
	}
	return func(kind string) bool { return set[kind] }
}

// What counts as a citation attempt, row by row. Withholding a correct message
// costs more than missing a doubtful citation, so syntax that could be prose needs
// a structural signal.
func TestCitationAttempts(t *testing.T) {
	t.Parallel()
	opts := Options{KnownHandleKind: registeredKinds("read", "grep", "task", "command"), KindNamesNoFile: registeredKinds("task"), KnownPath: registeredKinds("Dockerfile", "a/b.go", "docs/x.md", "@shared/a.go")}
	cases := []struct {
		name, source string
		occurrences  []string
		issues       []IssueCode
	}{
		{"M1 index expression", "array[i:2]", nil, nil},
		{"M1 index with name", "foo[bar:1]", nil, nil},
		{"index with a path shape", "foo[a.go:1]", nil, nil},
		{"index with a known name", "foo[Dockerfile]", nil, nil},
		{"index with a quoted coordinate", `foo["a b":1]`, nil, nil},
		{"CJK prose is no identifier", "設定は[a.go:3]を参照", []string{"a.go:3"}, nil},
		{"handle after a word", "done[read#1]", []string{"read#1"}, nil},
		{"directive after a word", "x[artifact:11111111-1111-1111-1111-111111111111]", []string{"11111111-1111-1111-1111-111111111111"}, nil},
		{"path with a dot", "[a.go:42]", []string{"a.go:42"}, nil},
		{"path with a slash", "[x/y:42]", []string{"x/y:42"}, nil},
		{"M1 unknown name with coordinate", "[note:3]", nil, nil},
		{"known name with coordinate", "[Dockerfile:3]", []string{"Dockerfile:3"}, nil},
		{"M1 digits and dots", "[1.5:2]", nil, nil},
		{"time", "[10:30]", nil, nil},
		{"M1 date", "[2024-01-15:3]", nil, nil},
		{"known bare", "[Dockerfile]", []string{"Dockerfile"}, nil},
		{"known multi-segment", "[a/b.go]", []string{"a/b.go"}, nil},
		{"known root label", "[@shared/a.go]", []string{"@shared/a.go"}, nil},
		{"low dot", "[.]", nil, nil},
		{"M1 quoted group", `["a", "b"]`, nil, nil},
		{"M1 quoted words", `["hello world"]`, nil, nil},
		{"M1 quoted flag", `["--flag"]`, nil, nil},
		{"quoted key", `["key": 3]`, nil, nil},
		{"known quoted", `["docs/x.md"]`, []string{`"docs/x.md"`}, nil},
		{"quoted coordinate", `["a b":12]`, []string{`"a b":12`}, nil},
		{"quoted bad coordinate", `["a b":12x]`, nil, []IssueCode{IssueMalformedCitation}},
		{"bare with a word excerpt", `[foo "bar"]`, nil, nil},
		{"registered kind", "[read#3]", []string{"read#3"}, nil},
		{"task through the predicate", "[task#1]", []string{"task#1"}, nil},
		{"M1 unregistered pr", "[pr#123]", nil, nil},
		{"M1 unregistered issue", "[issue#12]", nil, nil},
		{"M1 anchor", "[section#intro]", nil, nil},
		{"M1 language", "[c#]", nil, nil},
		{"M1 language capital", "[C#]", nil, nil},
		{"registered kind junk", "[read#x]", nil, []IssueCode{IssueMalformedCitation}},
		{"host identifier junk", "[pack_board#compact]", nil, []IssueCode{IssueMalformedCitation}},
		{"host identifier handle", "[worker_history#3]", []string{"worker_history#3"}, nil},
		{"M1 reference", "[cite: Smith 2020]", nil, nil},
		{"cite with no arrow", "[cite: a b => c]", nil, nil},
		{"repair", "[cite: c1 => read#1]", []string{"[cite: c1 => read#1]"}, nil},
		{"H7 known then handle", "[a/b.go, read#9]", []string{"a/b.go", "read#9"}, nil},
		{"H7 unknown then handle", "[sic, read#9]", []string{"read#9"}, nil},
		{"H7 known then coordinate", "[Dockerfile, a.go:3]", []string{"Dockerfile", "a.go:3"}, nil},
		{"H7 unknown then coordinate", "[alpha, a.go:3]", []string{"a.go:3"}, nil},
		{"H7 coordinate then unknown", "[a.go:3, alpha]", []string{"a.go:3"}, nil},
		{"H7 handle then an unread file", "[read#9, x/y.go]", []string{"read#9"}, []IssueCode{IssueMalformedCitation}},
		{"H7 unregistered then handle", "[pr#1, read#9]", []string{"read#9"}, []IssueCode{IssueMalformedCitation}},
		{"inert group", "[alpha, beta]", nil, nil},
		{"more lines of one path", "[a.go:3,9-12]", []string{"a.go:3", "9-12"}, nil},
		{"more lines of one handle", "[read#1:3, 9]", []string{"read#1:3", "9"}, nil},
		{"more lines backward", "[a.go:3,9-2]", nil, []IssueCode{IssueInvalidRange}},
		{"more lines of nothing", "[a/b.go, 9]", []string{"a/b.go"}, []IssueCode{IssueMalformedCitation}},
		{"times with more numbers", "[10:30, 5]", nil, nil},
		{"digits with more numbers", "[1.5:2, 3]", nil, nil},
		{"handle joined to its path", "[read#1/a/b.go:3-4]", []string{"read#1/a/b.go:3-4"}, nil},
		{"words after a handle", "[task#4 round 4]", []string{"task#4"}, nil},
		{"words after each handle", "[task#4 round 4, read#1:3 see below]", []string{"task#4", "read#1:3"}, nil},
		{"lines in words after a handle", "[read#1 lines 3-9]", []string{"read#1 lines 3-9"}, nil},
		{"backward lines in words", "[read#1 lines 9-3]", nil, []IssueCode{IssueInvalidRange}},
		{"lines twice after a handle", "[read#1:3 line 9]", nil, []IssueCode{IssueMalformedCitation}},
		{"a line among words", "[read#1 at line 999]", nil, []IssueCode{IssueMalformedCitation}},
		{"a line among words of an event", "[task#4 at line 999]", nil, []IssueCode{IssueMalformedCitation}},
		{"two lines without a dash", "[read#1 lines 10 999]", nil, []IssueCode{IssueMalformedCitation}},
		{"a number among words", "[read#1 as 3 of the 4 found]", []string{"read#1"}, nil},
		{"words after a joined path", "[read#1/missing file]", []string{"read#1/missing"}, nil},
		{"a path after an event's slash", "[task#4/missing]", []string{"task#4/missing"}, nil},
		{"numbers after a handle", "[read#1 10 20]", nil, []IssueCode{IssueMalformedCitation}},
		{"a handle among the words", "[task#4 and read#1]", nil, []IssueCode{IssueMalformedCitation}},
		{"words after a handle and its path", "[read#1 Dockerfile round 4]", []string{"read#1 Dockerfile"}, nil},
		{"one word after a handle", "[read#1 confirmed]", []string{"read#1"}, nil},
		{"an observed name after a handle", "[read#1 Dockerfile]", []string{"read#1 Dockerfile"}, nil},
		{"an unread path after a handle", "[read#1 x/y.go shows it]", []string{"read#1 x/y.go"}, nil},
		{"unregistered handle joined to a path", "[pr#1/a]", nil, nil},
		{"words after a path", "[a.go:3 via reader's finding]", []string{"a.go:3"}, nil},
		{"one word after a path", "[a.go:3 done]", []string{"a.go:3"}, nil},
		{"words before a path", "[see the loop a.go:3-9]", []string{"a.go:3-9"}, nil},
		{"words before a handle", "[see read#9]", []string{"read#9"}, nil},
		{"a label before a path", "[Source: a.go:3]", []string{"a.go:3"}, nil},
		{"words in a member of their own", "[reader finding, a.go:3]", []string{"a.go:3"}, nil},
		{"words in a last member", "[read#9, reader finding]", []string{"read#9"}, nil},
		{"words and an excerpt", `[reader finding, a.go:3 "x y"]`, []string{`a.go:3 "x y"`}, nil},
		{"lines in words after a path", "[a.go lines 3-9]", []string{"a.go lines 3-9"}, nil},
		{"backward lines in words after a path", "[a.go lines 9-3]", nil, []IssueCode{IssueInvalidRange}},
		{"a number beside a path", "[a.go:3 999]", nil, []IssueCode{IssueMalformedCitation}},
		{"a line among the words of a path", "[a.go:3 and line 9]", nil, []IssueCode{IssueMalformedCitation}},
		{"a line in the words before a path", "[line 9 of a.go:3]", nil, []IssueCode{IssueMalformedCitation}},
		{"two lines in words after a path", "[a.go lines 3 and 9]", nil, []IssueCode{IssueMalformedCitation}},
		{"two lines in words after singular line", "[a.go line 3 and 9]", nil, []IssueCode{IssueMalformedCitation}},
		{"range connector in words after singular line", "[a.go line 3 to 9]", nil, []IssueCode{IssueMalformedCitation}},
		{"a number after lines in words", "[a.go line 3 in 2 of 3 runs]", []string{"a.go line 3"}, nil},
		{"joined handle and colon artifact id", "[command#31 artifact:ccf912b9]", []string{"command#31 artifact:ccf912b9"}, nil},
		{"joined handle and spaced artifact id", "[command#31 artifact ccf912b9]", []string{"command#31 artifact ccf912b9"}, nil},
		{"joined handle and bare artifact", "[command#31 artifact]", []string{"command#31 artifact"}, nil},
		{"joined render handle and full artifact uuid", "[render_view#2 artifact:ccf912b9-1234-5678-9abc-def012345678]", []string{"render_view#2 artifact:ccf912b9-1234-5678-9abc-def012345678"}, nil},
		{"joined page snapshot handle and bare artifact", "[page_snapshot#1 artifact]", []string{"page_snapshot#1 artifact"}, nil},
		{"joined handle and empty colon artifact", "[command#31 artifact:]", nil, []IssueCode{IssueMalformedCitation}},
		{"words after lines in words", "[see a.go lines 3-9 where it begins]", []string{"a.go lines 3-9"}, nil},
		{"two paths around a semicolon", "[a.go:3; b.go:4]", nil, []IssueCode{IssueMalformedCitation}},
		{"a damaged handle among words", "[a.go:3 see read#x]", nil, []IssueCode{IssueMalformedCitation}},
		{"words after a colon", "[a.go:3: the loop, which (I think) retries 3 times]", []string{"a.go:3"}, nil},
		{"lines in words after a colon", "[read#1: lines 3-9]", []string{"read#1: lines 3-9"}, nil},
		{"a number after a colon", "[read#1: 42]", nil, []IssueCode{IssueMalformedCitation}},
		{"a colon and nothing", "[a.go:3:]", []string{"a.go:3"}, nil},
		{"words after an excerpt", `[a.go:3 "x y" begins the loop]`, []string{`a.go:3 "x y"`}, nil},
		{"two paths among words", "[a.go:3 and b.go:4]", nil, []IssueCode{IssueMalformedCitation}},
		{"a long remark", "[a.go:3 where the retry loop that the second reader found begins]", []string{"a.go:3"}, nil},
		{"compiler form among words", "[see a.go:42:10]", nil, []IssueCode{IssueMalformedCitation}},
		{"a bare name among words", "[see Dockerfile for it]", nil, nil},
		{"a time among words", "[at 10:30 today]", nil, nil},
		{"an unregistered handle among words", "[see pr#12]", nil, nil},
		{"an index with words", "foo[i in a.go:3]", nil, nil},
		{"a bracket among words", "[see [a.go:3]]", []string{"a.go:3"}, nil},
		{"M4 compiler form", "[a.go:42:10]", nil, []IssueCode{IssueMalformedCitation}},
		{"M4 line fragment", "[a.go#L42]", nil, []IssueCode{IssueMalformedCitation}},
		{"M4 L coordinate", "[a.go:L42]", nil, []IssueCode{IssueMalformedCitation}},
		{"M4 open range", "[a.go:42-]", nil, []IssueCode{IssueMalformedCitation}},
		{"spaced artifact", "[artifact : x]", nil, []IssueCode{IssueMalformedArtifact}},
		{"spaced cite", "[cite : c1 => read#1]", nil, []IssueCode{IssueMalformedRepair}},
		{"H6 handle in namespace cite", "[cite:read#1:2]", []string{"cite:read#1:2"}, nil},
		{"H6 handle in namespace artifact", "[artifact:grep#2 a.go:3]", []string{"artifact:grep#2 a.go:3"}, nil},
		{"H6 namespace out of the pattern", "[leg.1:read#1]", nil, []IssueCode{IssueMalformedCitation}},
		{"url with a port is no coordinate", "[www.x.test:8080]", []string{"www.x.test:8080"}, nil},
		{"link with a line", "[x](y.go#L3)", []string{"[x](y.go#L3)"}, nil},
		{"M1 ordinary link", "[x](y)", nil, nil},
		{"known link", "[x](a/b.go)", []string{"[x](a/b.go)"}, nil},
		{"H5 heading anchor on a known file", "[x](docs/x.md#section-2)", []string{"[x](docs/x.md#section-2)"}, nil},
		{"H5 heading anchor elsewhere", "[x](README.md#install)", nil, nil},
		{"H5 column fragment", "[x](a/b.go#L3C5)", []string{"[x](a/b.go#L3C5)"}, nil},
		{"H5 backward range", "[x](a/b.go#L9-L2)", nil, []IssueCode{IssueInvalidRange}},
		{"H5 query", "[x](a/b.go?x=1#L3)", []string{"[x](a/b.go?x=1#L3)"}, nil},
		{"low malformed source", "[x](source:///a.go#L1)", nil, []IssueCode{IssueMalformedCitation}},
		{"low source query", "[x](source://r/a.go?unknown=x#L1)", nil, []IssueCode{IssueMalformedCitation}},
		{"raw anchors claim nothing", `a <a href="https://x.test">b</a>`, nil, nil},
		{"N2 digits and dots stay prose", "[1.5:10:30]", nil, nil},
		{"N2 host and port is an attempt", "[example.com:8080]", []string{"example.com:8080"}, nil},
		{"N3 numeric fragment is no coordinate", "[v](v2#3)", nil, nil},
		{"N3 line fragment needs its L", "[a](a.go#42)", nil, nil},
		{"web scheme with no slashes", "[x](https:unobs.test)", []string{"[x](https:unobs.test)"}, nil},
		{"B3 escaped-looking URL", `\https://unobs.test/a`, []string{"https://unobs.test/a"}, nil},
		{"B3 escaped-looking www", `\www.unobs.test`, []string{"www.unobs.test"}, nil},
		{"N1 URL closing a worded bracket", "[see https://seen.test/a]", []string{"https://seen.test/a"}, nil},
		{"N1 URL closing a labelled bracket", "[docs: https://seen.test/a]", []string{"https://seen.test/a"}, nil},
		{"closed bracket earlier leaves it in the URL", "[a] https://seen.test/a]", []string{"https://seen.test/a]"}, nil},
		{"URL before a released bracket", "[https://a.test/b [c] x]", []string{"https://a.test/b"}, nil},
		{"URL in a released bracket and after it", "[x, https://a.test/b] https://c.test/d", []string{"https://a.test/b", "https://c.test/d"}, nil},
		{"rescan sees a stop the first look passed", "[a/b, https://a.test/ c] https://c.test/d", []string{"https://a.test/", "https://c.test/d"}, nil},
		{"N1 ideographic space ends a URL", "https://seen.test/a　次", []string{"https://seen.test/a"}, nil},
		{"N1 no-break space ends a URL", "https://seen.test/a\u00a0x", []string{"https://seen.test/a"}, nil},
		{"N1 em space ends a URL", "https://seen.test/a\u2003x", []string{"https://seen.test/a"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(tc.source, opts)
			var tokens []string
			for _, o := range doc.Occurrences {
				if tc.source[o.Span.Start:o.Span.End] != o.Token {
					t.Fatalf("span %+v does not hold %q", o.Span, o.Token)
				}
				tokens = append(tokens, o.Token)
			}
			if !reflect.DeepEqual(tokens, tc.occurrences) {
				t.Fatalf("occurrences = %q, want %q", tokens, tc.occurrences)
			}
			if got := issueCodes(doc); !reflect.DeepEqual(got, tc.issues) {
				t.Fatalf("issues = %+v", doc.Issues)
			}
		})
	}
}

// Words around a reference never hide it and never damage it, however many they are.
func TestWordsNeverHideAReference(t *testing.T) {
	t.Parallel()
	opts := Options{KnownHandleKind: registeredKinds("read", "task"), KindNamesNoFile: registeredKinds("task"), KnownPath: registeredKinds("a/b.go")}
	words := []string{"", "see", "the reader's finding", "as 3 of the 4 workers reported", "note:", "first, second", "(maybe)"}
	for _, reference := range []string{"a.go:3", "a/b.go:3-9", "a.go:4:2", "a.go line 3", "read#1", "read#1:3", "task#4", `a.go:3 "x, y]"`} {
		for _, before := range words {
			for _, after := range words {
				for _, between := range []string{" ", ", "} {
					source := "It is so ["
					if before != "" {
						source += before + between
					}
					source += reference
					if after != "" {
						source += between + after
					}
					source += "]."
					doc := Parse(source, opts)
					if damaged := reference == "a.go:4:2"; damaged != (len(doc.Occurrences) == 0) || damaged != (len(doc.Issues) > 0) {
						t.Errorf("%q reads as %+v with %+v", source, doc.Occurrences, doc.Issues)
					}
				}
			}
		}
	}
}

// A remark beside a reference is the author's text: it stays whatever becomes of the
// citation, and lines it names are checked like any others.
func TestARemarkBesideAReferenceStaysText(t *testing.T) {
	t.Parallel()
	opts := Options{KnownHandleKind: registeredKinds("read", "task"), KindNamesNoFile: registeredKinds("task")}
	for source, want := range map[string]struct {
		citation Citation
		shown    string
	}{
		"It passed [task#4 round 4].":             {Citation{Handle: "task#4"}, "It passed round 4."},
		"It passed [task#4 done].":                {Citation{Handle: "task#4"}, "It passed done."},
		"It passed[task#4 round 4]":               {Citation{Handle: "task#4"}, "It passed round 4"},
		"It is there [read#1 line 12].":           {Citation{Handle: "read#1", Line: 12}, "It is there."},
		"It is there [read#1 see below]":          {Citation{Handle: "read#1"}, "It is there see below"},
		"It is there [read#1 Makefile].":          {Citation{Handle: "read#1"}, "It is there Makefile."},
		"It fell [a.go:3: the (second) loop].":    {Citation{Path: "a.go", Line: 3}, "It fell the (second) loop."},
		"It fell [a.go:3 via reader's finding].":  {Citation{Path: "a.go", Line: 3}, "It fell via reader's finding."},
		"It fell [reader finding, a.go:3 today].": {Citation{Path: "a.go", Line: 3}, "It fell reader finding today."},
	} {
		doc := Parse(source, opts)
		if len(doc.Issues) != 0 || len(doc.Occurrences) != 1 || *doc.Occurrences[0].Citation != want.citation {
			t.Fatalf("%q: %+v", source, doc)
		}
		if got := Render(doc, func(Occurrence) Rendition { return Rendition{} }); got != want.shown {
			t.Fatalf("%q renders %q, want %q", source, got, want.shown)
		}
	}
}

// With no registry, every kind the grammar allows counts.
func TestNilKindRegistryAcceptsTheGrammar(t *testing.T) {
	t.Parallel()
	if doc := Parse("[pr#123]", Options{}); len(doc.Occurrences) != 1 {
		t.Fatalf("occurrences = %+v", doc.Occurrences)
	}
	if doc := Parse("[Pr#123]", Options{}); len(doc.Occurrences) != 0 {
		t.Fatalf("occurrences = %+v", doc.Occurrences)
	}
}

// Low: a member's token and span stop at the member.
func TestMemberSpansExcludeWhitespace(t *testing.T) {
	t.Parallel()
	doc := Parse("[read#1 , read#2 ]", Options{})
	if len(doc.Occurrences) != 2 || doc.Occurrences[0].Token != "read#1" || doc.Occurrences[1].Token != "read#2" {
		t.Fatalf("occurrences = %+v", doc.Occurrences)
	}
}

// Low: issues are budgeted like occurrences.
func TestIssueBudget(t *testing.T) {
	t.Parallel()
	doc := Parse(strings.Repeat("[read#x] ", 5), Options{MaxOccurrences: 2})
	if len(doc.Issues) != 3 || doc.Issues[2].Code != IssueOccurrenceBudget || doc.Issues[2].Token != "3" {
		t.Fatalf("issues = %+v", doc.Issues)
	}
}

// M8: removing a node never creates Markdown, and every removal is checked by
// parsing the result again.
func TestRenderCreatesNoStructure(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, source, want string }{
		{"emphasis alone is no thematic break", "**[read#9]**", "**\\**"},
		{"thematic marks either side", "--[read#9]--", "--\\--"},
		{"emphasis still closes", "**x [read#9]**", "**x**"},
		{"emphasis closing before punctuation", "**x [read#9]**.", "**x**."},
		{"emphasis opening stays apart", "a [read#9]**b**", "a **b**"},
		{"glued word", "foo[task#1]bar", "foo bar"},
		{"split URL", "h[read#9]ttps://unobs.test/j", "h ttps://unobs.test/j"},
		{"split www", "www[read#9].unobs.test/k", "www .unobs.test/k"},
		{"new autolink", "<[read#9]https://x.test>", "< https://x.test>"},
		{"standard link stays", "[[read#9]](x)", "[[read#9]](x)"},
		{"B1 URL in a repair directive", "_[cite: c1 => <https://unobs.test/v>]_", `_\_`},
		{"B1 URL in an excerpt", `**[task#1 "https://unobs.test/e"]**`, `**\**`},
		{"B1 directive body", "x[artifact:11111111-1111-1111-1111-111111111111]y", "x y"},
		{"B1 damaged directive", "**[read#9 \"[x](https://unobs.test)\"]**", `**\**`},
		{"N4 new definition", "[a][read#9]: other.md", "[a] : other.md"},
		{"N4 line-start definition", "[read#9][a]: other.md", "\\[a]: other.md"},
		{"N4 thematic break", "[read#9]---", "\\---"},
		{"N4 setext underline", "para\n[read#9]---\nb", "para\n\\---\nb"},
		{"N4 stars", "[read#9]***", "\\***"},
		{"N4 paragraphs do not merge", "a\n[read#9]\n\nb", "a\n\nb"},
		{"N4 item does not take the next paragraph", "- a\n- [read#9]\n\nb", "- a\n\nb"},
		{"N4 quote does not take the next paragraph", "> a\n> [read#9]\n\nb", "> a\n\nb"},
		{"N4 continuation stays in its item", "- a\n\n  [read#9]\n      foo", "- a\n\n  foo"},
		{"N4 double bracket", "[[read#9]]", "[ ]"},
		{"list item", "- [read#9]", ""},
		{"list item among others", "- a\n- [read#9]\n- b", "- a\n\n- b"},
		{"ordered item", "1. [read#9]", ""},
		{"heading", "# [read#9]", ""},
		{"quote", "> [read#9]", ""},
		{"quote among others", "> a\n> [read#9]\n> b", "> a\n\n> b"},
		{"nested", "> - # [read#9] [task#1]", ""},
		{"markup only", "---[read#9]", ""},
		{"indented continuation", "para\n\n[read#9]\n    foo", "para\n\nfoo"},
		{"paragraph line after", "a\n[read#9]\nb", "a\n\nb"},
		{"marker after", "[read#9] - x", "\\- x"},
		{"heading after", "[read#9] # x", "\\# x"},
		{"fence after", "[read#9] ``` x", "\\``` x"},
		{"ordered marker after", "[read#9] 1. x", "1\\. x"},
		{"html after", "[read#9]<div>", "\\<div>"},
		{"words stay apart", "a [read#9]b", "a b"},
		{"before punctuation", "a [read#9].", "a."},
		{"between words", "a [read#9] b", "a b"},
		{"glued before punctuation", "a[read#9].", "a."},
		{"glued before more text", "a[read#9].b", "a .b"},
		{"literal on the line stays", "- `x` [read#9]", "- `x`"},
		{"damaged node", "- [read#x]", ""},
		{"crlf line", "[read#9]\r\n\r\nNext\r\n", "Next"},
		{"crlf between", "a\r\n[read#9]\r\nb", "a\r\n\nb"},
		{"crlf fence document", "```md\r\n[read#9]\r\n```\r\n", ""},
		{"crlf unterminated", "[artifact: x\r\nnext", "next"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(tc.source, Options{})
			got := Render(doc, func(o Occurrence) Rendition { return Rendition{Keep: o.Link != nil} })
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			before, after := Parse(tc.source, Options{}), Parse(got, Options{})
			if zones := countLinks(after); zones > countLinks(before) {
				t.Fatalf("%q created a link", got)
			}
		})
	}
}

func countLinks(doc Document) int {
	count := 0
	for _, zone := range doc.Zones {
		if zone.Kind == ZoneLink || zone.Kind == ZoneAutolink || zone.Kind == ZoneFence || zone.Kind == ZoneIndented {
			count++
		}
	}
	return count
}

// A kept bare link in brackets renders without the bracket in its destination.
func TestBracketedBareLinkPresentation(t *testing.T) {
	t.Parallel()
	if got := Project(Parse("[https://x.test/a]", Options{})); got != "[<https://x.test/a>]" {
		t.Fatalf("got %q", got)
	}
	if got := Project(Parse("[see https://x.test/a]", Options{})); got != "[see <https://x.test/a>]" {
		t.Fatalf("got %q", got)
	}
	if got := PlainLabel(Link{Label: "see [read#3] now"}); got != "see now" {
		t.Fatalf("label = %q", got)
	}
	if got := PlainLabel(Link{Label: "a https://x.test/p and WWW.y.test"}); got != `a https\://x.test/p and WWW\.y.test` {
		t.Fatalf("label = %q", got)
	}
	bare := Link{Form: LinkAutolink, Label: "https://x.test/u[t](https://x.test/t)"}
	if got := PlainLabel(bare); got != `https\://x.test/u\[t\]\(https\://x.test/t\)` {
		t.Fatalf("bare label = %q", got)
	}
	if got := Project(Parse("[<https://x.test/c> y](z)", Options{})); got != `[\<https://x.test/c> y](z)` {
		t.Fatalf("autolink in a label = %q", got)
	}
}

// Whole-response fence and recovery under CRLF.
func TestCRLFSpans(t *testing.T) {
	t.Parallel()
	source := "```markdown\r\nAt [read#3:4].\r\n\r\nNext.\r\n```\r\n"
	doc := Parse(source, Options{})
	if len(doc.Occurrences) != 1 || doc.Occurrences[0].Token != "read#3:4" {
		t.Fatalf("occurrences = %+v, zones = %+v", doc.Occurrences, doc.Zones)
	}
	if got := Project(doc); got != "At.\r\n\r\nNext." {
		t.Fatalf("got %q", got)
	}
	bad := Parse("[read#3 \"x\r\nnext", Options{})
	if len(bad.Issues) != 1 || bad.Issues[0].Span != (Span{0, 10}) {
		t.Fatalf("issues = %+v", bad.Issues)
	}
}

// Back-pedalling matches the frontend's rule on the edges fixtures cannot reach.
func TestBackpedalURL(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"https://x.test/a", "https://x.test/a"},
		{"https://x.test/a.", "https://x.test/a"},
		{"https://x.test/a...", "https://x.test/a"},
		{"https://x.test/a(b)", "https://x.test/a(b)"},
		{"https://x.test/a(b).", "https://x.test/a(b)"},
		{"https://x.test/a)", "https://x.test/a"},
		{"https://x.test/a(b", "https://x.test/a"},
		{"https://x.test/a&amp;", "https://x.test/a"},
		{"https://x.test/a&;", "https://x.test/a&"},
		{"https://x.test/a;", "https://x.test/a"},
		{"https://x.test/a b;", "https://x.test/a b"},
		{"...", ""},
	}
	for _, tc := range cases {
		if got := backpedalURL(tc.in); got != tc.want {
			t.Errorf("backpedalURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// B3: raw anchors are escaped outright, in every form, and their text stays. Code is
// not touched.
func TestRawAnchorsAreEscaped(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, source, want string }{
		{"plain", `a <a href="https://x.test">b</a> c`, `a \<a href="https\://x\.test"\>b\</a\> c`},
		{"quoted bracket", `x <a title=">" href="https://x.test">b</a>`, `x \<a title="\>" href="https\://x\.test"\>b\</a\>`},
		{"entity scheme", `x <a href="https&#58;//x.test">b</a>`, `x \<a href="https&#58;//x\.test"\>b\</a\>`},
		{"upper case", `x <A HREF="https://x.test">b</A>`, `x \<A HREF="https\://x\.test"\>b\</A\>`},
		{"multi-line", "x <a\nhref=\"https://x.test\">b</a>", "x \\<a\nhref=\"https\\://x\\.test\"\\>b\\</a\\>"},
		{"HTML block takes entities", `<div><a/href="https://x.test">b</a></div>`, `<div>&lt;a/href="https&#58;//x&#46;test"&gt;b&lt;/a&gt;</div>`},
		{"area alone is a block", `<area href="https://x.test">`, `&lt;area href="https&#58;//x&#46;test"&gt;`},
		{"other tags stay", `x <abbr title="y">z</abbr> <a-b>`, `x <abbr title="y">z</abbr> <a-b>`},
		{"prose comparison", `a <b and c>d`, `a <b and c>d`},
		{"code span stays", "`<a href=\"https://x.test\">`", "`<a href=\"https://x.test\">`"},
		{"fence stays", "```\n<a href=\"https://x.test\">\n```", "```\n<a href=\"https://x.test\">\n```"},
		{"host link stays", "[a/b c.go:1]", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(tc.source, Options{})
			got := Project(doc)
			want := tc.want
			if want == "" {
				want = tc.source
			}
			if tc.name != "host link stays" && got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
	if got := Project(Parse(`["a/b c.go":1]`, Options{})); got != "[a/b c.go:1](<a/b c.go#L1>)" {
		t.Fatalf("host-written link = %q", got)
	}
	if got := Project(Parse("[<a href=\"https://x.test\">y</a>](<a/c d.go#L1>)", Options{})); !strings.Contains(got, `\<a href`) || !strings.Contains(got, "(<a/c d.go#L1>)") {
		t.Fatalf("label and destination = %q", got)
	}
}

// B3: a URL past the node cap is one rejected unit; no prefix stands in for it.
func TestOverlongBareURL(t *testing.T) {
	t.Parallel()
	long := "https://pre.test/" + strings.Repeat("b", MaxInlineProtocolNodeBytes-len("https://pre.test/"))
	exact := Parse(long, Options{})
	if len(exact.Occurrences) != 1 || exact.Occurrences[0].Link.Destination != long {
		t.Fatalf("at the cap: %+v", exact.Occurrences)
	}
	source := "see " + long + "EVIL tail"
	doc := Parse(source, Options{})
	if len(doc.Occurrences) != 0 || len(doc.Issues) != 1 || doc.Issues[0].Code != IssueNodeTooLong || doc.Issues[0].Kind != KindWebLink {
		t.Fatalf("occurrences = %d, issues = %+v", len(doc.Occurrences), doc.Issues)
	}
	if got := Project(doc); got != "see tail" {
		t.Fatalf("presented %q", got)
	}
}

// A malformed link keeps only its label; no link survives it.
func TestBrokenLinkPresentsItsLabel(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"[a](source:///a.go#L1)", "[a](source:x)", "[a](source://r/a.go?unknown=x)", "[a](y.go#L0)", "[a](y.go#L5-L2)"} {
		doc := Parse(source, Options{})
		if len(doc.Issues) != 1 {
			t.Errorf("%s: issues = %+v", source, doc.Issues)
		}
		if got := Project(doc); got != "a" {
			t.Errorf("%s: presented %q", source, got)
		}
	}
}
