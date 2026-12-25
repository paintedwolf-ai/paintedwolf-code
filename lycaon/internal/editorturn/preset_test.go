package editorturn

import (
	"path"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPresetBoundaryTableIsClosedAndComplete(t *testing.T) {
	cases := []struct {
		preset  api.EditorActionPreset
		profile string
		writes  bool
		finding bool
	}{
		{api.EditorActionPresetInspectFile, InspectToolProfileID, false, false},
		{api.EditorActionPresetEditFile, ToolProfileID, true, false},
		{api.EditorActionPresetEditSibling, ToolProfileID, true, false},
		{api.EditorActionPresetFixFinding, ToolProfileID, true, true},
	}
	for _, tc := range cases {
		boundary, ok := PresetBoundaryFor(tc.preset)
		if !ok {
			t.Fatalf("preset %s has no boundary", tc.preset)
		}
		if boundary.ToolProfile != tc.profile || boundary.Writes != tc.writes ||
			boundary.RequiresFinding != tc.finding || !boundary.RequiresTarget {
			t.Fatalf("preset %s boundary = %+v", tc.preset, boundary)
		}
	}
	if _, ok := PresetBoundaryFor("made_up"); ok {
		t.Fatal("unknown presets must have no implementation")
	}
}

// A turn may write its own file whatever the name, and beyond it only what the
// preset adds.
func TestPresetsPinTheFileTheyWereStartedOn(t *testing.T) {
	names := []string{"app/[id].tsx", "[...slug]/page.tsx", "a**b.go", "plain.go"}
	for char := '!'; char <= '~'; char++ {
		if char != '/' {
			names = append(names, "folder"+string(char)+"x/file"+string(char)+"y.go")
		}
	}
	root := t.TempDir()
	for preset, boundary := range presetBoundaries {
		for _, target := range names {
			pin := sandbox.TurnWritePin{RootPath: root, Globs: boundary.WritePins(target)}
			for _, other := range names {
				want := boundary.Writes && (other == target || boundary.SiblingWrites && path.Dir(other) == path.Dir(target))
				if got := pin.Allows(root, other); got != want {
					t.Errorf("%s on %s may write %s = %v, want %v", preset, target, other, got, want)
				}
			}
			if sibling := path.Join(path.Dir(target), "sibling.go"); pin.Allows(root, sibling) != boundary.SiblingWrites {
				t.Errorf("%s on %s may write %s = %v", preset, target, sibling, !boundary.SiblingWrites)
			}
		}
	}
}
