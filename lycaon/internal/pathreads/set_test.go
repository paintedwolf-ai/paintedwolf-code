package pathreads

import "testing"

func TestSetRecognizesWhatCanChangeAResult(t *testing.T) {
	var s Set
	s.Add(Entry, "/p/src/a.go")
	s.Add(Entry, "/p/missing/config")
	s.Add(Listing, "/p/docs")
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
	s.Add(Unknown, "")
	if s.Complete() {
		t.Error("a set with an unknown read is complete")
	}
}
