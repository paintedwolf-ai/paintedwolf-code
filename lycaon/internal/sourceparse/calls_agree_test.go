package sourceparse

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// callDifferences are the languages whose notes and graph differ on purpose.
var callDifferences = map[string]string{
	"html":   "The relations of an HTML file describe the document. Notes also show the calls in its scripts.",
	"promql": "PromQL cannot declare a function, so a note about a call would lead nowhere.",
}

// callSource is one file to compare.
type callSource struct{ name, path, text string }

func callSources(t *testing.T) map[string][]callSource {
	t.Helper()
	out := map[string][]callSource{}
	for _, s := range grammar.Samples {
		out[s.Lang] = append(out[s.Lang], callSource{"sample", s.Path, s.Text})
		if text := grammar.Calls[s.Lang]; text != "" {
			out[s.Lang] = append(out[s.Lang], callSource{"calls", s.Path, text})
		}
		data, err := os.ReadFile(filepath.Join("..", "..", "test", "testdata", "opengrep", s.Lang+".yaml"))
		if os.IsNotExist(err) {
			continue
		}
		testutil.FailErr(t, "read scan corpus", err)
		var corpus struct {
			Cases []struct{ Name, File, Source string }
		}
		testutil.FailErr(t, "parse scan corpus", yaml.Unmarshal(data, &corpus))
		for _, c := range corpus.Cases {
			if filekind.LanguageForPath(c.File) == s.Lang {
				out[s.Lang] = append(out[s.Lang], callSource{c.Name, c.File, c.Source})
			}
		}
	}
	return out
}

// graphCall is a call site of the graph. Its name is empty when the callee is
// computed.
type graphCall struct {
	start, end int64
	name       string
}

func graphCalls(t *testing.T, s callSource) (sites []graphCall) {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	source := graph.NewSourceWithBudget(cache, workspace{s.path: s.text}, New(), nil)
	defer func() { testutil.FailErr(t, "close source", source.Close()) }()
	snap, err := source.Load(t.Context(), []string{"calls", "unresolved_calls", "nodes"})
	testutil.FailErr(t, "load calls", err)
	spans := map[string][2]int64{}
	cols := schemaCols(t, "nodes")
	for _, row := range snap.Tables["nodes"] {
		spans[reqString(t, row, cols, "id")] = [2]int64{reqInt64(t, row, cols, "start_byte"), reqInt64(t, row, cols, "end_byte")}
	}
	add := func(id, name string) {
		span := spans[id]
		sites = append(sites, graphCall{span[0], span[1], name})
	}
	cols = schemaCols(t, "calls")
	for _, row := range snap.Tables["calls"] {
		add(reqString(t, row, cols, "site_id"), reqString(t, row, cols, "callee"))
	}
	cols = schemaCols(t, "unresolved_calls")
	for _, row := range snap.Tables["unresolved_calls"] {
		name := optString(t, row, cols, "spelling")
		if reqString(t, row, cols, "reason") == string(relation.ReasonDynamicDispatch) {
			name = ""
		}
		add(reqString(t, row, cols, "site_id"), name)
	}
	return sites
}

// compareCalls pairs every note with the innermost site that holds it, and
// returns what is left on either side. A Dart site is the argument list that
// follows the name.
func compareCalls(lang, text string, sites []graphCall, notes []repomap.CallReference) (differ []string) {
	taken := make([]bool, len(sites))
	for _, n := range notes {
		best := -1
		for i, s := range sites {
			holds := s.start <= int64(n.StartByte) && int64(n.EndByte) <= s.end || lang == "dart" && s.start == int64(n.EndByte)
			if holds && !taken[i] && (best < 0 || s.end-s.start < sites[best].end-sites[best].start) {
				best = i
			}
		}
		if best < 0 {
			differ = append(differ, "only a note: "+excerpt(text, n.StartByte))
			continue
		}
		taken[best] = true
	}
	for i, s := range sites {
		if !taken[i] && s.name != "" {
			differ = append(differ, "only in the graph: "+excerpt(text, int(s.start)))
		}
	}
	return differ
}

func excerpt(text string, at int) string {
	line, _, _ := strings.Cut(text[at:], "\n")
	return line[:min(len(line), 60)]
}

// noteCalls lists the calls that a reader of the outline facts sees.
func noteCalls(t *testing.T, path, text string) []repomap.CallReference {
	t.Helper()
	src := []byte(text)
	facts, tree := repomap.TagsFromBytesWithGrammar(t.Context(), path, src, fileoutline.DeclarationGrammar(t.Context(), path, src), repomap.NavigationFacts)
	if tree != nil {
		tree.Release()
	}
	return facts.Calls
}

// Notes beside a file and the relations of the workspace database say the same
// about what is a call, in a file with a syntax error too.
func TestNotesAndGraphAgreeOnCalls(t *testing.T) {
	t.Parallel()
	sources := callSources(t)
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			var differ []string
			compared := 0
			for _, s := range sources[lang] {
				texts := []string{s.text}
				for _, broken := range grammar.Breaks(lang, s.text) {
					texts = append(texts, broken.Text)
				}
				for _, text := range texts {
					sites := graphCalls(t, callSource{s.name, s.path, text})
					notes := noteCalls(t, s.path, text)
					compared += len(sites) + len(notes)
					for _, d := range compareCalls(lang, text, sites, notes) {
						differ = append(differ, s.name+": "+d)
					}
				}
			}
			slices.SortFunc(differ, cmp.Compare[string])
			reason, expected := callDifferences[lang]
			switch {
			case expected && len(differ) == 0:
				t.Errorf("the notes and the graph agree; remove the exception %q", reason)
			case !expected && len(differ) != 0:
				t.Errorf("%d differences:\n%s", len(differ), strings.Join(differ[:min(len(differ), 20)], "\n"))
			case grammar.Calls[lang] != "" && compared == 0:
				t.Error("no call was compared")
			}
		})
	}
}

// A form that declares something reads its names, slots and parameters. Only
// the expressions inside them run, and here those all call run.
func TestDeclaringFormsCallOnlyTheirExpressions(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"(defclass c (b) ((s :initform (run 1)) (u :type list)) (:documentation \"d\"))",
		"(define-condition c (b) ((s :initform (run 1))) (:report \"d\"))",
		"(defstruct (p (:include q)) (s (run 1)) u)",
		"(deftype d (&optional (n 1)) (run n))",
		"(define-modify-macro m (&optional (n (run 1))) +)",
	} {
		s := callSource{"form", "a.lisp", text + "\n"}
		sites := graphCalls(t, s)
		var got []string
		for _, site := range sites {
			got = append(got, site.name)
		}
		for _, note := range noteCalls(t, s.path, s.text) {
			got = append(got, note.Name)
		}
		if !slices.Equal(got, []string{"run", "run"}) {
			t.Errorf("%s: the graph and the notes call %q", text, got)
		}
	}
}
