package repomap_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestTagsFromBytesCSSSelectors(t *testing.T) {
	src := []byte(":root {\n  --bg: #fff;\n}\nbody {\n  margin: 0;\n}\n#board {\n  display: grid;\n}\n.cell {\n  width: 48px;\n}\n.cell:hover,\n.cell:not(.occupied) {\n  background: #eee;\n}\nbutton[disabled] {\n  opacity: 0.5;\n}\n@keyframes pulse {\n  from { opacity: 1; }\n  to { opacity: 0.4; }\n}\n")
	outcome := repomap.TagsFromBytes(context.Background(), "style.css", src)
	if outcome.Language != "css" {
		t.Fatalf("language = %q, want css", outcome.Language)
	}
	type item struct {
		kind, name string
		line       int
	}
	want := []item{
		{"rule", ":root", 1},
		{"rule", "body", 4},
		{"id", "#board", 7},
		{"class", ".cell", 10},
		{"rule", ".cell:hover, .cell:not(.occupied)", 13},
		{"rule", "button[disabled]", 17},
		{"function", "pulse", 20},
	}
	if len(outcome.Tags) != len(want) {
		t.Fatalf("tags = %+v, want %+v", outcome.Tags, want)
	}
	for i, w := range want {
		got := outcome.Tags[i]
		if got.Kind != w.kind || got.Name != w.name || got.Line != w.line {
			t.Fatalf("tag[%d] = %+v, want %+v", i, got, w)
		}
	}
}

// Health and definitions read the same text, so a stylesheet that counts as
// clean lists every selector.
func TestCleanStylesheetListsItsSelectors(t *testing.T) {
	const rules = " {\n  .card { gap: 1rem; }\n  #board { gap: 1rem; }\n}\n.after { gap: 1rem; }\n"
	for name, header := range map[string]string{
		"older media query":     "@media (min-width: 600px)",
		"range":                 "@media (width >= 600px)",
		"reversed range":        "@media (600px <= width)",
		"bounded range":         "@media (100px <= width <= 600px)",
		"ratio":                 "@media (aspect-ratio >= 16 / 9)",
		"combined ranges":       "@media screen and (width >= 48rem) and (height < 90rem)",
		"container range":       "@container (width >= 400px)",
		"named container range": "@container sidebar (inline-size > 30em)",
		"dotted layer":          "@layer framework.base",
		"comment token":         "<!-- -->\n@media screen",
	} {
		t.Run(name, func(t *testing.T) {
			src := header + rules
			if report := syntaxhealth.Analyze(t.Context(), "css", "", []byte(src), tsparse.Analysis); report.Status != syntaxhealth.StatusClean {
				t.Fatalf("health = %+v, want clean", report)
			}
			outcome := repomap.TagsFromBytes(t.Context(), "style.css", []byte(src))
			var got []string
			for _, tag := range outcome.Tags {
				got = append(got, tag.Name)
			}
			for _, span := range outcome.Definitions {
				if text := src[span.StartByte:span.EndByte]; !strings.HasPrefix(text, span.Name+" {") {
					t.Errorf("%s spans %q", span.Name, text)
				}
			}
			if want := []string{".card", "#board", ".after"}; !slices.Equal(got, want) {
				t.Fatalf("selectors = %v, want %v", got, want)
			}
		})
	}
}

func TestDockerfileStageNeedsNoFinalLineBreak(t *testing.T) {
	const src = "FROM alpine AS build\nRUN make\nFROM scratch"
	want := repomap.TagsFromBytes(t.Context(), "Dockerfile", []byte(src+"\n"))
	got := repomap.TagsFromBytes(t.Context(), "Dockerfile", []byte(src))
	if len(want.Definitions) != 2 || !slices.Equal(got.Definitions, want.Definitions) {
		t.Fatalf("definitions = %+v, want %+v", got.Definitions, want.Definitions)
	}
}
