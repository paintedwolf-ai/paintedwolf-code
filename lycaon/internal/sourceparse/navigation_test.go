package sourceparse

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

func navigationFile(lang, path string, src []byte) graph.File {
	return graph.File{Lang: lang, Path: path, Digest: fmt.Sprintf("%x", sha256.Sum256(src)), Size: int64(len(src))}
}

func TestNavigationSharesHostAndEmbeddedSyntax(t *testing.T) {
	for _, tc := range []struct {
		lang, path, source string
		parses             uint64
	}{
		{"go", "main.go", "package p\nfunc f(){g()}\n", 1},
		{"python", "main.py", "def f():\n    return g()\n", 1},
		{"vue", "page.vue", "<script setup>function f(){g()}</script>", 2},
		{"vue", "page.vue", `<script lang="ts" setup>function f():void{g()}</script>`, 2},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c := graph.NewCacheWithBudget(nil)
			defer c.Close()
			src := []byte(tc.source)
			f := navigationFile(tc.lang, tc.path, src)
			ctx, done, err := c.BeginProjection(t.Context(), "root", f.Size, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			p := New()
			syn, facts, err := p.ParseNavigation(ctx, f, src)
			if err != nil {
				t.Fatal(err)
			}
			if p.ParseCount() != tc.parses || len(facts.Calls) == 0 || len(syn.Nodes) == 0 || syn.RetainedBytes() <= (graph.Syntax{}).RetainedBytes() {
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

func TestNavigationRejectsUnadmittedAndIncompleteInput(t *testing.T) {
	c := graph.NewCacheWithBudget(nil)
	defer c.Close()
	p := New()
	for _, source := range []string{"def broken(:\n", `<script setup lang="unknown">fn()</script>`, `<script setup>function (</script>`} {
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
		if err != nil {
			t.Fatal(err)
		}
		syn, facts, err := p.ParseNavigation(ctx, f, src)
		done()
		if err == nil || len(syn.Nodes) > 0 || facts.HasTagger || len(facts.Calls) > 0 {
			t.Fatalf("published partial %q: %v", source, err)
		}
	}
}
