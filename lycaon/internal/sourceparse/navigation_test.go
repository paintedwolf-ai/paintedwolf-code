package sourceparse

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	ts "github.com/odvcencio/gotreesitter"
)

func navigationFile(lang, path string, src []byte) graph.File {
	return graph.File{Lang: lang, Path: path, Digest: fmt.Sprintf("%x", sha256.Sum256(src)), Size: int64(len(src))}
}

func TestNavigationSharesHostAndEmbeddedSyntax(t *testing.T) {
	for _, tc := range []struct {
		lang, path, source string
		parses, calls      uint64
	}{
		{"go", "main.go", "package p\nfunc f(){g()}\n", 1, 1},
		{"python", "main.py", "def f():\n    return g()\n", 1, 1},
		{"vue", "page.vue", "<script setup>function f(){g()}</script>", 2, 1},
		{"vue", "page.vue", `<script lang="ts" setup>function f():void{g()}</script>`, 2, 1},
		{"vue", "empty.vue", "<script setup></script>", 1, 0},
		{"vue", "blank.vue", "<script setup>\n \t\r\n</script>", 1, 0},
		{"vue", "unicode.vue", "<script setup>\u2003\u00a0</script>", 1, 0},
		{"vue", "leading.vue", "<script setup>\n </script>\n<script>function f(){g()}</script>", 2, 1},
		{"vue", "trailing.vue", "<script setup>function f(){g()}</script>\n<style>\t </style>", 2, 1},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c := graph.NewCacheWithBudget(nil)
			defer c.Close()
			src := []byte(tc.source)
			f := navigationFile(tc.lang, tc.path, src)
			ctx, done, err := c.BeginProjection(t.Context(), "root", f.Size, nil)
			testutil.FailErr(t, "c.BeginProjection failed", err)
			defer done()
			p := New()
			syn, facts, err := p.ParseNavigation(ctx, f, src)
			testutil.FailErr(t, "p.ParseNavigation failed", err)
			if p.ParseCount() != tc.parses || uint64(len(facts.Calls)) != tc.calls || len(syn.Nodes) == 0 || syn.RetainedBytes() <= (graph.Syntax{}).RetainedBytes() {
				t.Fatalf("parses=%d calls=%v nodes=%d", p.ParseCount(), facts.Calls, len(syn.Nodes))
			}
			if _, _, err := p.ParseNavigation(ctx, f, src); err == nil || p.ParseCount() != tc.parses {
				t.Fatal("replayed a single-file reservation")
			}
			done()
			if c.Stats().Bytes != 0 {
				t.Fatal("reservation retained")
			}
			want, err := New().Parse(t.Context(), f, src)
			if err != nil || !reflect.DeepEqual(syn, want) {
				t.Fatalf("combined syntax differs from standalone: %v\ngot %+v\nwant %+v", err, syn, want)
			}
		})
	}
}

// A region the graph does not read is a gap in the facts, never a reason to
// refuse the syntax that a standalone parse accepts.
func TestNavigationKeepsSyntaxBesideAnEmbeddedGap(t *testing.T) {
	for _, tc := range []struct{ lang, source string }{
		{"vue", `<script setup>function f(){g()}</script><script>function (</script>`},
		{"vue", `<script setup>function f(){g()}</script><style lang="scss">$a: 1;</style>`},
		{"html", `<script>function f(){g()}</script><script>function (</script>`},
		{"html", `<script>function f(){g()}</script><script lang="coffee">f = 1</script>`},
	} {
		t.Run(tc.lang+tc.source, func(t *testing.T) {
			c := graph.NewCacheWithBudget(nil)
			defer c.Close()
			src := []byte(tc.source)
			f := navigationFile(tc.lang, "page."+tc.lang, src)
			ctx, done, err := c.BeginProjection(t.Context(), "root", f.Size, nil)
			testutil.FailErr(t, "c.BeginProjection failed", err)
			defer done()
			syn, facts, err := New().ParseNavigation(ctx, f, src)
			testutil.FailErr(t, "p.ParseNavigation failed", err)
			want, err := New().Parse(t.Context(), f, src)
			testutil.FailErr(t, "standalone parse", err)
			if !reflect.DeepEqual(syn, want) || len(facts.Gaps) != 1 || len(facts.Calls) == 0 {
				t.Fatalf("gaps=%+v calls=%+v syntax matches standalone=%v", facts.Gaps, facts.Calls, reflect.DeepEqual(syn, want))
			}
		})
	}
}

func TestNavigationRejectsUnadmittedAndIncompleteInput(t *testing.T) {
	c := graph.NewCacheWithBudget(nil)
	defer c.Close()
	p := New()
	for _, source := range []string{
		"def broken(:\n",
		`<script setup lang="unknown">fn()</script>`,
		`<script setup>function (</script>`,
		`<script>function f(){g()}</script><script setup>function (</script>`,
	} {
		src := []byte(source)
		f := navigationFile("vue", "page.vue", src)
		if src[0] == 'd' {
			f = navigationFile("python", "p.py", src)
		}
		before := p.ParseCount()
		if _, _, err := p.ParseNavigation(t.Context(), f, src); err == nil || p.ParseCount() != before {
			t.Fatal("unreserved parser work")
		}
		ctx, done, err := c.BeginProjection(t.Context(), "root", f.Size, nil)
		testutil.FailErr(t, "c.BeginProjection failed", err)
		syn, facts, err := p.ParseNavigation(ctx, f, src)
		done()
		if err == nil || len(syn.Nodes) > 0 || facts.HasTagger || len(facts.Calls) > 0 {
			t.Fatalf("published partial %q: %v", source, err)
		}
	}
}

// Either visitor can win the sealed cohort. Only a child already released
// by the navigation-only reader can require a second projection.
func TestOverlappingNavigationChecksChildHealth(t *testing.T) {
	for _, lang := range []string{"vue", "html"} {
		for _, healthy := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/healthy=%v", lang, healthy), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					code := "function f(){g()}"
					if !healthy {
						code = "function ("
					}
					src := []byte("<script setup>" + code + "</script>")
					file := navigationFile(lang, "index."+lang, src)
					var hosts, children atomic.Int32
					gate := make(chan struct{})
					p := New()
					owner := p.Scope(tsparse.WithParseObserver(t.Context(), func(_ *ts.Language, b []byte) {
						if bytes.Equal(b, src) {
							hosts.Add(1)
							<-gate
						} else {
							children.Add(1)
						}
					}))
					cache := graph.NewCacheWithBudget(nil)
					defer cache.Close()
					ctx, release, err := cache.BeginProjection(owner, "root", file.Size, nil)
					testutil.FailErr(t, "cache.BeginProjection failed", err)
					defer release()
					entry := filekind.GrammarForPath(file.Path)
					var navErr, projectionErr error
					var syn graph.Syntax
					var facts repomap.TreeFacts
					go func() {
						navErr = repomap.BorrowFacts(owner, *entry, src, repomap.NavigationFacts, func(*ts.Tree, repomap.TreeFacts) error { return nil })
					}()
					synctest.Wait()
					go func() { syn, facts, projectionErr = p.ParseNavigation(ctx, file, src) }()
					synctest.Wait()
					close(gate)
					synctest.Wait()
					if hosts.Load() != 1 || children.Load() < 1 || children.Load() > 2 {
						t.Fatalf("host=%d children=%d", hosts.Load(), children.Load())
					}
					if healthy {
						if navErr != nil || projectionErr != nil || len(facts.Calls) == 0 || len(syn.Nodes) == 0 {
							t.Fatalf("shared result nav=%v projection=%v calls=%v nodes=%d", navErr, projectionErr, facts.Calls, len(syn.Nodes))
						}
					} else if lang == "html" {
						// The graph reads no script in HTML, so only the facts miss one.
						if projectionErr != nil || len(syn.Nodes) == 0 || len(facts.Gaps) != 1 {
							t.Fatalf("html beside an invalid script: %v, nodes=%d gaps=%+v", projectionErr, len(syn.Nodes), facts.Gaps)
						}
					} else if projectionErr == nil || len(syn.Nodes) > 0 || facts.HasTagger {
						t.Fatal("invalid script admitted by overlapping navigation")
					}
				})
			})
		}
	}
}
