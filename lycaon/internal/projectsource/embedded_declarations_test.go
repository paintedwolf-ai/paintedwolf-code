package projectsource

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// A page or component declares what its scripts declare. Each script is parsed
// once with its own grammar, and one that cannot be read costs only itself.
func TestScriptsInPagesAreDeclarations(t *testing.T) {
	const guess = "<p>function guessed() {}</p>\n"
	large := strings.Repeat("<!-- padding -->\n", 20_000)
	for name, tc := range map[string]struct {
		file, source string
		want         []declindex.ExtractedDeclaration
		partial      bool
	}{
		"HTML": {
			file: "a.html", source: guess + "<script>\nfunction go() {}\n</script>\n",
			want: []declindex.ExtractedDeclaration{{Name: "go", Kind: "function", Line: 3}},
		},
		"large HTML": {
			file: "large.html", source: "<script>function go() {}</script>\n" + large,
			want: []declindex.ExtractedDeclaration{{Name: "go", Kind: "function", Line: 1}},
		},
		"Vue": {
			file: "A.vue", source: "<script setup lang=\"ts\">\ninterface Shape { x: number }\nfunction go(): void {}\n</script>\n",
			want: []declindex.ExtractedDeclaration{{Name: "Shape", Kind: "type", Line: 2}, {Name: "go", Kind: "function", Line: 3}},
		},
		"Svelte": {
			file: "A.svelte", source: "<script context=\"module\" lang=\"ts\">\nexport function load(): void {}\n</script>\n<script>\nfunction go() {}\n</script>\n{#snippet row()}{/snippet}\n",
			want: []declindex.ExtractedDeclaration{{Name: "load", Kind: "function", Line: 2}, {Name: "go", Kind: "function", Line: 5}, {Name: "row", Kind: "function", Line: 7}},
		},
		"Astro": {
			file: "a.astro", source: "---\nfunction title(): string { return 'x' }\n---\n<script>\nfunction go() {}\n</script>\n",
			want: []declindex.ExtractedDeclaration{{Name: "title", Kind: "function", Line: 2}, {Name: "go", Kind: "function", Line: 5}},
		},
		"unreadable script": {
			file: "a.svelte", source: "<script>\nfunction go() {}\n</script>\n<script lang=\"coffee\">\nf = -> 1\n</script>\n",
			want: []declindex.ExtractedDeclaration{{Name: "go", Kind: "function", Line: 2}}, partial: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var parses atomic.Int32
			ctx := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { parses.Add(1) })
			got := DefaultDeclarationExtractor().ExtractDeclarations(ctx, tc.file, []byte(tc.source))
			if got.Partial != tc.partial || (got.Err != nil) != tc.partial {
				t.Fatalf("extraction = %+v, want partial = %v", got, tc.partial)
			}
			for i := range got.Declarations {
				got.Declarations[i].Ordinal = 0
			}
			if !slices.Equal(got.Declarations, tc.want) {
				t.Fatalf("declarations = %+v, want %+v", got.Declarations, tc.want)
			}
			readable := strings.Count(tc.source, "</script>") + strings.Count(tc.source, "---\n")/2
			if tc.partial {
				readable--
			}
			if want := int32(1 + readable); parses.Load() != want {
				t.Fatalf("parsed %d times, want %d", parses.Load(), want)
			}
		})
	}
}
