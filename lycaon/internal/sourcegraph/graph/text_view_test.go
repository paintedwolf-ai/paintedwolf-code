package graph

import (
	"context"
	"errors"
	"testing"
)

type plainTestView struct {
	id    Identity
	files []File
	data  map[string][]byte
}

func (v *plainTestView) Identity() Identity { return v.id }
func (v *plainTestView) Files(context.Context, Reads) ([]File, error) {
	return v.files, nil
}
func (v *plainTestView) Read(_ context.Context, f File) ([]byte, error) {
	return v.data[f.Path], nil
}
func (v *plainTestView) Validate(context.Context) error { return nil }
func (v *plainTestView) PythonPackageMarker(context.Context, string) (PackageMarker, error) {
	return PackageMarkerAbsent, nil
}

type stubTextParser struct{}

func (stubTextParser) Version() string { return "stub-v1" }
func (stubTextParser) Parse(context.Context, File, []byte) (Syntax, error) {
	return Syntax{}, nil
}

func TestSourceOpenTextRequiresTextView(t *testing.T) {
	view := &plainTestView{
		id:    Identity{RootID: "r1", SnapshotID: "snap1", Label: "root"},
		files: []File{{Path: "a.go", Lang: "go", Digest: "abc"}},
		data:  map[string][]byte{"a.go": []byte("package a\n")},
	}
	cache := NewCacheWithBudget(nil)
	defer cache.Close()
	src := NewSourceWithBudget(cache, view, stubTextParser{}, nil)
	defer src.Close()

	if _, ok, _, err := src.OpenText(t.Context(), "a.go", true); !errors.Is(err, ErrTextUnavailable) {
		t.Fatalf("Source.OpenText without TextView = (ok=%v, err=%v), want ErrTextUnavailable", ok, err)
	}
	if paths, _, err := src.ListTextPaths(t.Context()); !errors.Is(err, ErrTextUnavailable) {
		t.Fatalf("Source.ListTextPaths without TextView = (paths=%v, err=%v), want ErrTextUnavailable", paths, err)
	}
}
