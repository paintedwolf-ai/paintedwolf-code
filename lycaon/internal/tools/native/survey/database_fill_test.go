package survey

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
)

// A new source uses the same committed facts as the first question.
func TestWholeQuestionReadsEveryImport(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for _, total := range []int{1, maxUnreadFacts + 1} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			root := t.TempDir()
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			for i := range total {
				writeSurveyFixtureFile(t, root, fmt.Sprintf("part%d.py", i), fmt.Appendf(nil, "import decimal as part%d_%d\n", total, i))
			}
			catalog := sourcecatalog.New()
			defer func() { testutil.FailErr(t, "drain catalog", catalog.Drain(t.Context())) }()
			for pass := range 2 {
				view, source, _ := scopedSource(t, root, tc)
				view.Catalog = catalog
				// The shared worker outlives its caller, so it runs without
				// the question's operation label.
				var question tsparsetest.Counter
				before := tsparsetest.Total(workcount.Background)
				got, ok, err := source.LoadQuestion(question.Count(t.Context()), []string{"imports"}, relation.Question{})
				shared := tsparsetest.Total(workcount.Background) - before
				if question.Load() != 0 || pass == 0 && shared == 0 || pass > 0 && shared != 0 {
					t.Errorf("pass %d made %d shared parses and %d separate parses", pass, shared, question.Load())
				}
				testutil.FailErr(t, "all imports", err)
				if !ok || len(got.Tables["imports"]) != total {
					t.Fatalf("answered %t with %d of %d imports", ok, len(got.Tables["imports"]), total)
				}
			}
		})
	}
}

// A change that ended before a question began is part of the answer, also while
// the watch has yet to report it.
func TestWholeQuestionReadsWhatTheWatchHasNotReported(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	writeSurveyFixtureFile(t, root, "first.py", []byte("import decimal\n"))
	repochangetest.ControlStream(t, root, repochange.SettleUnproven) // It reports nothing.
	repochangetest.Watch(t, root)
	if watch := repochange.Coverage(root); !watch.Complete || watch.Opened.Value == 0 {
		t.Fatalf("the folder is not watched: %+v", watch)
	}
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	catalog := sourcecatalog.New()
	defer func() { testutil.FailErr(t, "drain catalog", catalog.Drain(t.Context())) }()
	for step, change := range []struct {
		name, text string
		imports    int
	}{
		{"first.py", "import decimal\n", 1},
		{"second.py", "import bisect\n", 2},
		{"first.py", "import decimal\nimport heapq\n", 3},
	} {
		writeSurveyFixtureFile(t, root, change.name, []byte(change.text))
		view, source, _ := scopedSource(t, root, tc)
		view.Catalog = catalog
		answer, ok, err := source.LoadQuestion(t.Context(), []string{"imports"}, relation.Question{})
		if err != nil || !ok || len(answer.Tables["imports"]) != change.imports {
			t.Fatalf("step %d: answered %t with %d imports, %v, want %d", step, ok, len(answer.Tables["imports"]), err, change.imports)
		}
	}
}

type heldExtractor struct {
	declindex.DeclarationExtractor
	reached, resume chan struct{}
}

func (e heldExtractor) ExtractDeclarations(ctx context.Context, path string, content []byte) declindex.DeclarationExtraction {
	if path == "second.py" {
		close(e.reached)
		select {
		case <-e.resume:
		case <-ctx.Done():
		}
	}
	return e.DeclarationExtractor.ExtractDeclarations(ctx, path, content)
}

func TestQuestionsJoinTheSameRead(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	catalog := sourcecatalog.New()
	defer func() { testutil.FailErr(t, "drain", catalog.Drain(t.Context())) }()
	writeSurveyFixtureFile(t, root, "first.py", []byte("import decimal\n"))
	first, seed, _ := scopedSource(t, root, tc)
	first.Catalog = catalog
	_, _, err := seed.LoadQuestion(t.Context(), []string{"imports"}, relation.Question{})
	testutil.FailErr(t, "first import", err)
	writeSurveyFixtureFile(t, root, "second.py", []byte("import bisect\n"))
	req, facts := first.facts.query(first)
	held := heldExtractor{req.Extractor, make(chan struct{}), make(chan struct{})}
	resume := sync.OnceFunc(func() { close(held.resume) })
	defer resume()
	req.Extractor = held
	catalog.Trees.FillFacts(t.Context(), req, facts)
	testutil.AwaitClosed(t, "reading second file", held.reached)

	type result struct {
		rows int
		ok   bool
		err  error
	}
	for _, stop := range []bool{true, false} {
		view, source, _ := scopedSource(t, root, tc)
		view.Catalog = catalog
		reused := workcount.For("catalog_declaration_files_reused")
		before := reused.Count(view.Root.ID)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan result, 1)
		go func() {
			answer, ok, err := source.LoadQuestion(ctx, []string{"imports"}, relation.Question{})
			done <- result{len(answer.Tables["imports"]), ok, err}
		}()
		testutil.WaitFor(t, "question sees first file", func() bool {
			return len(done) > 0 || reused.Count(view.Root.ID) > before
		})
		if stop {
			cancel()
		} else {
			resume()
		}
		got := testutil.Receive(t, "answer", done)
		cancel()
		if stop {
			var progress *relation.Filling
			if got.ok || got.rows != 0 || !errors.Is(got.err, context.Canceled) || !errors.As(got.err, &progress) || progress.Read != 1 || progress.Total != 2 {
				t.Fatalf("stop gave %+v, progress %+v", got, progress)
			}
		} else if got.err != nil || !got.ok || got.rows != 2 {
			t.Fatalf("completed read gave %+v", got)
		}
	}
}
