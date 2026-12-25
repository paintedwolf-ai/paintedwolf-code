package overlayplan_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
)

func TestTouchingFollowsItsDefinitionFromBothSides(t *testing.T) {
	kinds := []overlayplan.PathKind{overlayplan.File, overlayplan.RemovedFolder, overlayplan.Folder}
	var paths []overlayplan.Path
	for _, root := range []string{"one", "two"} {
		for _, rel := range []string{"a", "a/b", "a/b/c", "ab", "a.b/c"} {
			for _, kind := range kinds {
				paths = append(paths, overlayplan.Path{RootID: root, Rel: rel, Kind: kind})
			}
		}
	}
	holds := func(p, q overlayplan.Path) bool {
		return p.Kind != overlayplan.Folder && strings.HasPrefix(q.Rel, p.Rel+"/")
	}
	for _, p := range paths {
		one := overlayplan.NewTouching()
		one.Add("p", []overlayplan.Path{p})
		for _, q := range paths {
			same := p.Rel == q.Rel && (p.Kind != overlayplan.Folder || q.Kind != overlayplan.Folder)
			want := p.RootID == q.RootID && (same || holds(p, q) || holds(q, p))
			if got := slices.Equal(one.By(q), []string{"p"}); got != want || !want && one.By(q) != nil {
				t.Errorf("%+v touches %+v: %v, want %v", p, q, one.By(q), want)
			}
		}
	}
	all := overlayplan.NewTouching()
	for i, p := range paths {
		all.Add(fmt.Sprint(i), []overlayplan.Path{p})
	}
	for i, p := range paths {
		for _, id := range all.By(p) {
			var j int
			_, _ = fmt.Sscan(id, &j)
			if !slices.Contains(all.By(paths[j]), fmt.Sprint(i)) {
				t.Errorf("%+v touches %+v and not the other way round", paths[j], p)
			}
		}
	}
}
