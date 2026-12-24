package graph_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A call that a syntax error takes away leaves its name among the lost words,
// so nothing can be said to have no callers.
func TestSyntaxErrorHidesNoCallSilently(t *testing.T) {
	t.Parallel()
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			parser := sourceparse.New()
			for _, s := range grammar.Samples {
				if s.Lang != lang {
					continue
				}
				file := graph.File{Path: s.Path, Lang: lang}
				for _, text := range []string{s.Text, grammar.Calls[lang]} {
					whole, lost, err := graph.KnownCalls(t.Context(), parser, file, []byte(text))
					testutil.FailErr(t, "read the source", err)
					if lost != nil {
						t.Fatalf("the source has an error of its own:\n%s", text)
					}
					for _, broken := range grammar.Breaks(lang, text) {
						now, lost, err := graph.KnownCalls(t.Context(), parser, file, []byte(broken.Text))
						testutil.FailErr(t, "read the broken source", err)
						for _, call := range whole {
							start, kept := broken.Now(call.Start, call.End)
							if !kept || lost == nil || lost(call.Name) {
								continue
							}
							if !slices.ContainsFunc(now, func(c graph.NamedCall) bool { return c.Start == start && c.Name == call.Name }) {
								t.Errorf("the call of %q at %d is neither known nor lost:\n%s", call.Name, start, broken.Text)
							}
						}
					}
				}
			}
		})
	}
}
