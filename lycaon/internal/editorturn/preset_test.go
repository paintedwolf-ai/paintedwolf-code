package editorturn

import (
	"context"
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

func TestPresetWritePins(t *testing.T) {
	edit, _ := PresetBoundaryFor(api.EditorActionPresetEditFile)
	if got := edit.WritePins("pkg/main.go"); len(got) != 1 || got[0] != "pkg/main.go" {
		t.Fatalf("edit_file pins = %v", got)
	}
	sibling, _ := PresetBoundaryFor(api.EditorActionPresetEditSibling)
	if got := sibling.WritePins("pkg/main.go"); len(got) != 2 || got[1] != "pkg/*" {
		t.Fatalf("edit_sibling pins = %v", got)
	}
	inspect, _ := PresetBoundaryFor(api.EditorActionPresetInspectFile)
	if got := inspect.WritePins("pkg/main.go"); got != nil {
		t.Fatalf("inspect_file must never pin writes: %v", got)
	}
}

func TestPresetWritePinsLiteralPathsAndEnforcement(t *testing.T) {
	root := t.TempDir()
	edit, _ := PresetBoundaryFor(api.EditorActionPresetEditFile)
	sibling, _ := PresetBoundaryFor(api.EditorActionPresetEditSibling)

	cases := []struct {
		name         string
		target       string
		allowExact   []string
		denyExact    []string
		allowSibling []string
		denySibling  []string
	}{
		{
			name:         "dynamic route brackets",
			target:       "pages/[id]/index.ts",
			allowExact:   []string{"pages/[id]/index.ts"},
			denyExact:    []string{"pages/i/index.ts", "pages/d/index.ts", "pages/[id]/other.ts", "pages/[id]/index.ts ", " pages/[id]/index.ts"},
			allowSibling: []string{"pages/[id]/index.ts", "pages/[id]/sibling.ts"},
			denySibling:  []string{"pages/i/sibling.ts", "pages/d/sibling.ts", "pages/[id]/nested/deep.ts"},
		},
		{
			name:         "bracket negation",
			target:       "pages/[!a]/index.ts",
			allowExact:   []string{"pages/[!a]/index.ts"},
			denyExact:    []string{"pages/b/index.ts", "pages/a/index.ts"},
			allowSibling: []string{"pages/[!a]/index.ts", "pages/[!a]/peer.ts"},
			denySibling:  []string{"pages/b/peer.ts", "pages/[!a]/sub/peer.ts"},
		},
		{
			name:         "double star segment",
			target:       "pages/**/index.ts",
			allowExact:   []string{"pages/**/index.ts"},
			denyExact:    []string{"pages/a/b/index.ts", "pages/index.ts"},
			allowSibling: []string{"pages/**/index.ts", "pages/**/peer.ts"},
			denySibling:  []string{"pages/a/peer.ts", "pages/**/sub/peer.ts"},
		},
		{
			name:         "unmatched bracket",
			target:       "pages/[unclosed/index.ts",
			allowExact:   []string{"pages/[unclosed/index.ts"},
			denyExact:    []string{"pages/u/index.ts"},
			allowSibling: []string{"pages/[unclosed/index.ts", "pages/[unclosed/peer.ts"},
			denySibling:  []string{"pages/u/peer.ts", "pages/[unclosed/sub/peer.ts"},
		},
		{
			name:         "question mark",
			target:       "pages/a?b/index.ts",
			allowExact:   []string{"pages/a?b/index.ts"},
			denyExact:    []string{"pages/axb/index.ts"},
			allowSibling: []string{"pages/a?b/index.ts", "pages/a?b/peer.ts"},
			denySibling:  []string{"pages/axb/peer.ts"},
		},
		{
			name:         "literal edges and metacharacters",
			target:       " pages/[id].ts ",
			allowExact:   []string{" pages/[id].ts "},
			denyExact:    []string{"pages/[id].ts ", " pages/[id].ts", " pages/i.ts "},
			allowSibling: []string{" pages/[id].ts ", " pages/peer.ts"},
			denySibling:  []string{"pages/peer.ts", " pages/sub/peer.ts"},
		},
		{
			name:         "folder with trailing space",
			target:       "pkg /main.go",
			allowExact:   []string{"pkg /main.go"},
			denyExact:    []string{"pkg/main.go", "pkg /other.go"},
			allowSibling: []string{"pkg /main.go", "pkg /other.go"},
			denySibling:  []string{"pkg/main.go", "pkg /sub/other.go"},
		},
		{
			name:         "root file with brackets",
			target:       "[id].ts",
			allowExact:   []string{"[id].ts"},
			denyExact:    []string{"i.ts", "other.ts"},
			allowSibling: []string{"[id].ts", "other.ts"},
			denySibling:  []string{"sub/other.ts"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exactPin := sandbox.TurnWritePin{RootPath: root, Globs: edit.WritePins(tc.target)}
			for _, p := range tc.allowExact {
				if !exactPin.Allows(root, p) {
					t.Fatalf("exact pin %v denied target %q", exactPin.Globs, p)
				}
			}
			for _, p := range tc.denyExact {
				if exactPin.Allows(root, p) {
					t.Fatalf("exact pin %v unexpectedly allowed %q", exactPin.Globs, p)
				}
			}

			sibPin := sandbox.TurnWritePin{RootPath: root, Globs: sibling.WritePins(tc.target)}
			for _, p := range tc.allowSibling {
				if !sibPin.Allows(root, p) {
					t.Fatalf("sibling pin %v denied %q", sibPin.Globs, p)
				}
			}
			for _, p := range tc.denySibling {
				if sibPin.Allows(root, p) {
					t.Fatalf("sibling pin %v unexpectedly allowed %q", sibPin.Globs, p)
				}
			}
		})
	}

	// Unsupported names fail closed without dropping the pin.
	for _, unsupported := range []string{`pages\index.ts`, "pages//index.ts"} {
		pins := edit.WritePins(unsupported)
		if len(pins) == 0 {
			t.Fatalf("WritePins(%q) returned empty slice; must fail closed rather than drop pin", unsupported)
		}
		pin := sandbox.TurnWritePin{RootPath: root, Globs: pins}
		for _, cand := range []string{unsupported, "pages/index.ts", "pages/other.ts"} {
			if pin.Allows(root, cand) {
				t.Fatalf("fail-closed pin for %q unexpectedly allowed %q", unsupported, cand)
			}
		}
	}
}

func TestEditorActionPresetThroughSandboxWriteScope(t *testing.T) {
	root := t.TempDir()
	boundary := sandbox.NewBoundary(
		sandbox.Config{ProjectRootRequired: true},
		[]sandbox.ToolProfile{{ID: ToolProfileID, Tools: map[string]bool{"write": true}}},
	)
	baseCtx := context.Background()

	editPreset, ok := PresetBoundaryFor(api.EditorActionPresetEditFile)
	if !ok {
		t.Fatal("missing edit_file preset")
	}
	editPinned := sandbox.WithTurnWritePin(baseCtx, sandbox.TurnWritePin{
		RootPath: root,
		Globs:    editPreset.WritePins("pages/[id]/index.ts"),
	})
	if err := boundary.AssertWriteScope(editPinned, root, "pages/[id]/index.ts", ToolProfileID); err != nil {
		t.Fatalf("edit_file pin denied target: %v", err)
	}
	for _, denied := range []string{"pages/i/index.ts", "pages/[id]/sibling.ts"} {
		if err := boundary.AssertWriteScope(baseCtx, root, denied, ToolProfileID); err != nil {
			t.Fatalf("unpinned control for %q failed unexpectedly: %v", denied, err)
		}
		if err := boundary.AssertWriteScope(editPinned, root, denied, ToolProfileID); err == nil {
			t.Fatalf("edit_file pin unexpectedly allowed %q", denied)
		}
	}

	sibPreset, ok := PresetBoundaryFor(api.EditorActionPresetEditSibling)
	if !ok {
		t.Fatal("missing edit_sibling preset")
	}
	sibPinned := sandbox.WithTurnWritePin(baseCtx, sandbox.TurnWritePin{
		RootPath: root,
		Globs:    sibPreset.WritePins("pkg /main.go"),
	})
	for _, allowed := range []string{"pkg /main.go", "pkg /peer.go"} {
		if err := boundary.AssertWriteScope(sibPinned, root, allowed, ToolProfileID); err != nil {
			t.Fatalf("edit_sibling pin denied %q: %v", allowed, err)
		}
	}
	for _, denied := range []string{"pkg/main.go", "pkg /sub/peer.go"} {
		if err := boundary.AssertWriteScope(baseCtx, root, denied, ToolProfileID); err != nil {
			t.Fatalf("unpinned control for %q failed unexpectedly: %v", denied, err)
		}
		if err := boundary.AssertWriteScope(sibPinned, root, denied, ToolProfileID); err == nil {
			t.Fatalf("edit_sibling pin unexpectedly allowed %q", denied)
		}
	}
}
