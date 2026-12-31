// Package definition finds the declaration a name in the person's editor
// refers to. The source graph decides it. For a name that the graph leaves
// undecided, the answer is every declaration with that name.
package definition

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/symbolsearch"
)

// Question is a name at a place in a file.
type Question struct {
	Project            projectsource.ProjectSource
	RootID, Path, Name string
	// Line is one-based and Column is the name's first UTF-16 unit, also
	// one-based. Zero leaves either unknown.
	Line, Column int
	Unsaved      Unsaved
}

// Unsaved is the text of open documents that differs from the disk, by path.
type Unsaved struct {
	Text map[string]string
	// Unread lists the documents whose text was not loaded.
	Unread []string
}

type Candidate struct {
	RootID, Path string
	Line         int
	Kind         projectsource.SourceSymbolKind
	Snippet      string
}

type Answer struct {
	// Candidates are ordered by their distance from the question.
	Candidates []Candidate
	// Truncated reports that further declarations may exist.
	Truncated bool
}

// NameSearch finds the declarations spelled name in the files it admits.
type NameSearch func(ctx context.Context, name string, admits func(rootID, path, name string) bool) (symbolsearch.Result, error)

func Resolve(ctx context.Context, catalog *sourcecatalog.Catalog, q Question, names NameSearch) (Answer, error) {
	root, err := projectsource.SelectSourceRoot(q.Project, q.RootID)
	if err != nil {
		return Answer{}, err
	}
	q.Path = strings.TrimPrefix(path.Clean("/"+q.Path), "/")
	v := &projectView{catalog: catalog, project: q.Project, root: root, asked: q.Path, unsaved: q.Unsaved}
	found, decided, err := v.refers(ctx, q)
	if err != nil {
		return Answer{}, err
	}
	answer := Answer{Candidates: found}
	if !decided {
		if answer, err = byName(ctx, root, q, names); err != nil {
			return Answer{}, err
		}
	}
	answer.Truncated = answer.Truncated || v.incomplete
	slices.SortStableFunc(answer.Candidates, q.nearer)
	return answer, nil
}

func (v *projectView) refers(ctx context.Context, q Question) ([]Candidate, bool, error) {
	text, err := v.text(q.Path)
	if err != nil {
		return nil, false, ctx.Err()
	}
	at, ok := q.place(text)
	if !ok {
		return nil, false, nil
	}
	source := graph.NewSourceWithBudget(v.catalog.Syntax, v, sourceparse.New(), nil)
	defer func() { _ = source.Close() }()
	declared, err := source.Refers(ctx, at)
	if err != nil {
		return nil, false, err
	}
	out := make([]Candidate, 0, len(declared))
	for _, d := range declared {
		kind, known := projectsource.SymbolKindOf(d.Kind)
		switch {
		case known:
		case d.Kind == callform.Macro || d.Kind == callform.Event:
			kind = projectsource.SourceSymbolKindFunction
		default:
			kind = projectsource.SourceSymbolKindType
		}
		out = append(out, Candidate{RootID: v.root.ID, Path: d.Path, Line: d.Line, Kind: kind, Snippet: strings.Clone(projectsource.DeclarationLine(d.Text, d.Line))})
	}
	return out, len(declared) != 0, ctx.Err()
}

// place finds the name in the text. The text can have changed since the
// question, so the name must still be there.
func (q Question) place(text string) (graph.Place, bool) {
	if q.Line < 1 {
		return graph.Place{}, false
	}
	line := text
	for range q.Line - 1 {
		_, rest, more := strings.Cut(line, "\n")
		if !more {
			return graph.Place{}, false
		}
		line = rest
	}
	line, _, _ = strings.Cut(line, "\n")
	at := byteColumn(line, q.Column-1)
	if q.Column < 1 {
		at = wordIndex(line, q.Name)
	}
	if at < 0 || !strings.HasPrefix(line[at:], q.Name) {
		return graph.Place{}, false
	}
	return graph.Place{Path: q.Path, Line: q.Line, Column: at + 1}, true
}

func byteColumn(line string, units int) int {
	for i, r := range line {
		if units <= 0 {
			return i
		}
		units -= max(1, utf16.RuneLen(r))
	}
	return len(line)
}

func wordIndex(line, name string) int {
	word := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for from := 0; from < len(line); {
		i := strings.Index(line[from:], name)
		if i < 0 {
			return -1
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(line[:i])
		after, size := utf8.DecodeRuneInString(line[i+len(name):])
		if !word(before) && !word(after) {
			return i
		}
		from = i + len(name) + size
	}
	return -1
}

func byName(ctx context.Context, root projectroot.RootRef, q Question, names NameSearch) (Answer, error) {
	open := func(path string) bool {
		_, held := q.Unsaved.Text[path]
		return held || slices.Contains(q.Unsaved.Unread, path)
	}
	result, err := names(ctx, q.Name, func(_, path, _ string) bool { return !open(path) })
	if err != nil {
		return Answer{}, err
	}
	answer := Answer{Truncated: result.Limited || result.Incomplete() || result.Coverage.Incomplete() || len(q.Unsaved.Unread) > 0}
	for _, m := range result.Symbols {
		answer.Candidates = append(answer.Candidates, Candidate{RootID: m.RootID, Path: m.Path, Line: m.Line, Kind: m.Kind, Snippet: m.Signature})
	}
	for path, text := range q.Unsaved.Text {
		if !strings.Contains(text, q.Name) {
			continue
		}
		symbols, err := projectsource.SourceSymbolsForContent(ctx, path, []byte(text))
		answer.Truncated = answer.Truncated || err != nil
		for _, s := range symbols {
			if s.Name == q.Name && s.Kind != projectsource.SourceSymbolKindHeading {
				answer.Candidates = append(answer.Candidates, Candidate{RootID: root.ID, Path: path, Line: s.Line, Kind: s.Kind, Snippet: projectsource.DeclarationLine(text, s.Line)})
			}
		}
	}
	return answer, ctx.Err()
}

// nearer orders candidates for reading. It never decides what a name refers to.
func (q Question) nearer(a, b Candidate) int {
	distance := func(c Candidate) (int, int) {
		switch {
		case c.Path == q.Path:
			return 0, max(c.Line-q.Line, q.Line-c.Line)
		case path.Dir(c.Path) == path.Dir(q.Path):
			return 1, 0
		default:
			return 2, strings.Count(c.Path, "/")
		}
	}
	aNear, aFar := distance(a)
	bNear, bFar := distance(b)
	return cmp.Or(cmp.Compare(aNear, bNear), cmp.Compare(aFar, bFar), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line))
}
