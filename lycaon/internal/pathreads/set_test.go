package pathreads

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSetRecognizesWhatCanChangeAResult(t *testing.T) {
	var s Set
	for path, kind := range map[string]Kind{"/p/src/a.go": Entry, "/p/missing/config": Entry, "/p/docs": Listing} {
		testutil.FailErr(t, "record "+path, s.Add(kind, path))
	}
	for path, want := range map[string]struct{ written, replaced bool }{
		"/p/src/a.go":        {true, true},
		"/p/src/b.go":        {false, false},
		"/p/src":             {false, true},
		"/p/missing":         {false, true},
		"/p/missing/config":  {true, true},
		"/p/docs":            {false, true},
		"/p/docs/new.md":     {false, true},
		"/p/docs/sub/new.md": {false, false},
		"/p/docsother":       {false, false},
	} {
		if written, replaced := s.Written(path), s.Replaced(path); written != want.written || replaced != want.replaced {
			t.Errorf("%s: written %t, replaced %t; want %+v", path, written, replaced, want)
		}
	}
	if !s.Complete() {
		t.Error("a set of known paths is not complete")
	}
	Observer(s.Add).Repository()
	if !s.Repository() || !s.Complete() {
		t.Error("the repository's state is not recorded as something that is followed")
	}
	Observer(s.Add).Unfollowed()
	if s.Complete() {
		t.Error("a set with something that is not followed is complete")
	}
}
