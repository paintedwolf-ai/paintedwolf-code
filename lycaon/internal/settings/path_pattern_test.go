package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
)

func TestPathPatternCoversSlashBeforeClean(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	folder := projectroot.RootRef{ID: "r1", Path: root}

	type expectation struct {
		pattern     string
		direct      bool // a.go directly in root
		nested      bool // sub/a.go one deeper
		docsDirect  bool // docs/guide.md
		docsNested  bool // sub/docs/guide.md
		outsideFile bool // <outside>/a.go
		outsideDeep bool // <outside>/sub/a.go
	}
	cases := []expectation{
		{pattern: "*", direct: true, nested: true, docsDirect: true, docsNested: true, outsideFile: true, outsideDeep: true},
		{pattern: "**", direct: true, nested: true, docsDirect: true, docsNested: true, outsideFile: true, outsideDeep: true},
		{pattern: "./*", direct: true, nested: false, docsDirect: false, docsNested: false, outsideFile: false, outsideDeep: false},
		{pattern: "./**", direct: true, nested: true, docsDirect: true, docsNested: true, outsideFile: false, outsideDeep: false},
		{pattern: "*.go", direct: true, nested: true, docsDirect: false, docsNested: false, outsideFile: true, outsideDeep: true},
		{pattern: "./*.go", direct: true, nested: false, docsDirect: false, docsNested: false, outsideFile: false, outsideDeep: false},
		{pattern: "docs", direct: false, nested: false, docsDirect: true, docsNested: true, outsideFile: false, outsideDeep: false},
		{pattern: "./docs", direct: false, nested: false, docsDirect: true, docsNested: false, outsideFile: false, outsideDeep: false},
		{pattern: "docs/", direct: false, nested: false, docsDirect: true, docsNested: false, outsideFile: false, outsideDeep: false},
		{pattern: filepath.Join(outside, "*"), direct: false, nested: false, docsDirect: false, docsNested: false, outsideFile: true, outsideDeep: false},
		{pattern: filepath.Join(outside, "**"), direct: false, nested: false, docsDirect: false, docsNested: false, outsideFile: true, outsideDeep: true},
		{pattern: outside, direct: false, nested: false, docsDirect: false, docsNested: false, outsideFile: true, outsideDeep: true},
		{pattern: "", direct: false, nested: false, docsDirect: false, docsNested: false, outsideFile: false, outsideDeep: false},
	}

	targets := []struct {
		name  string
		rel   string
		abs   string
		inDir bool
		want  func(expectation) bool
	}{
		{name: "direct", rel: "a.go", abs: filepath.Join(root, "a.go"), inDir: true, want: func(e expectation) bool { return e.direct }},
		{name: "nested", rel: "sub/a.go", abs: filepath.Join(root, "sub", "a.go"), inDir: true, want: func(e expectation) bool { return e.nested }},
		{name: "docs_direct", rel: "docs/guide.md", abs: filepath.Join(root, "docs", "guide.md"), inDir: true, want: func(e expectation) bool { return e.docsDirect }},
		{name: "docs_nested", rel: "sub/docs/guide.md", abs: filepath.Join(root, "sub", "docs", "guide.md"), inDir: true, want: func(e expectation) bool { return e.docsNested }},
		{name: "outside_direct", abs: filepath.Join(outside, "a.go"), want: func(e expectation) bool { return e.outsideFile }},
		{name: "outside_nested", abs: filepath.Join(outside, "sub", "a.go"), want: func(e expectation) bool { return e.outsideDeep }},
	}

	for _, tc := range cases {
		rule := settings.PathRuleEverywhere(tc.pattern, []projectroot.RootRef{folder})
		reviewCfg := settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: tc.pattern}}}
		for _, target := range targets {
			want := target.want(tc)
			if target.inDir {
				if got := settings.PathPatternCovers(root, tc.pattern, target.rel); got != want {
					t.Errorf("PathPatternCovers(%q, %q) rel = %v, want %v", tc.pattern, target.rel, got, want)
				}
				if got := reviewCfg.MatchesReviewPath("write", root, target.rel); got != want {
					t.Errorf("ReviewConfig.MatchesReviewPath(%q, %q) rel = %v, want %v", tc.pattern, target.rel, got, want)
				}
			}
			if got := settings.PathPatternCovers(root, tc.pattern, target.abs); got != want {
				t.Errorf("PathPatternCovers(%q, %q) abs = %v, want %v", tc.pattern, target.abs, got, want)
			}
			if got := reviewCfg.MatchesReviewPath("write", root, target.abs); got != want {
				t.Errorf("ReviewConfig.MatchesReviewPath(%q, %q) abs = %v, want %v", tc.pattern, target.abs, got, want)
			}
			place := projectroot.Place{Abs: filepath.ToSlash(target.abs)}
			if target.inDir {
				place.Root = folder
				place.Rel = target.rel
			}
			if got := rule.Covers(place); got != want {
				t.Errorf("PathRule.Covers(%q, %s) = %v, want %v", tc.pattern, target.name, got, want)
			}
		}
	}
}
