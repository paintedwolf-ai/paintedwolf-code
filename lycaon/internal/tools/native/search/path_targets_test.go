package search

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Review names exactly the operands a search opens: never a pattern or an
// expression word, and never one path fewer.
func TestSearchOperandsAreDeclaredTargets(t *testing.T) {
	h := newHarness(t, nil)
	read := func(paths ...string) []commandprogram.PathTarget {
		out := []commandprogram.PathTarget{}
		for _, path := range paths {
			out = append(out, commandprogram.PathTarget{Path: path})
		}
		return out
	}
	for source, want := range map[string][]commandprogram.PathTarget{
		"tree":                     read(),
		"tree one two":             read("one", "two"),
		"tree -f -L 2 one":         read("one"),
		"grep word one two":        read("one", "two"),
		"grep -e word one":         read("one"),
		"grep -f words one":        read("words", "one"),
		"rg word one":              read("one"),
		"rg --files one two":       read("one", "two"),
		"find -L one two -name x":  read("one", "two"),
		"find one ( -name x )":     read("one"),
		"find -name x":             read(),
		"find one -name x -delete": {{Path: "one", Write: true}},
	} {
		prepared, err := h.owners.Prepare(t.Context(), mustPaths(t, h), h.dispatch, requestFor(h, strings.Fields(source)...))
		testutil.FailErr(t, source, err)
		if !slices.Equal(prepared.Review.PathTargets, want) {
			t.Errorf("%s: targets %+v, want %+v", source, prepared.Review.PathTargets, want)
		}
	}
}
