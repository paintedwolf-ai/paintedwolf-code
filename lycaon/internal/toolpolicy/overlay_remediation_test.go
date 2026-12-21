package toolpolicy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A content write to any format-gated overlay file under a bound project root
// is a repair; nested, outside, symlinked-outside, unbound, or ungated paths
// are never admitted.
func TestOverlayRepairWritesAreTheFormatGatedFiles(t *testing.T) {
	const writer = "edit"
	if !toolcontract.MutatesContent(writer) {
		t.Fatalf("%s does not mutate content", writer)
	}
	root := t.TempDir()
	outside := t.TempDir()
	eval := rules.EvalContext{EvalContext: conditions.EvalContext{
		ProjectDir:       root,
		OverlayRootPaths: []string{root},
	}}

	for _, name := range settingsoverlay.FormatGatedFiles() {
		rel := settingsoverlay.Rel(name)
		abs := filepath.Join(root, filepath.FromSlash(rel))
		for _, path := range []string{rel, "./" + rel, abs} {
			if !isOverlayRemediationWrite(eval, writer, map[string]any{"path": path}) {
				t.Fatalf("bound overlay write to %s should be admitted as repair", path)
			}
		}
		for _, denied := range []string{
			"vendor/" + rel,
			"nested/" + rel,
			"../other/" + rel,
			filepath.Join(outside, filepath.FromSlash(rel)),
		} {
			if isOverlayRemediationWrite(eval, writer, map[string]any{"path": denied}) {
				t.Fatalf("unbound/outside path %s must not be admitted as repair", denied)
			}
		}
	}

	if isOverlayRemediationWrite(eval, writer, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.BasenameLimits)}) {
		t.Fatal("a write to an ungated overlay file must not be admitted as repair")
	}

	// Missing or ambiguous authority must deny.
	relFormat := settingsoverlay.Rel(settingsoverlay.FormatFileName)
	if isOverlayRemediationWrite(rules.EvalContext{}, writer, map[string]any{"path": relFormat}) {
		t.Fatal("missing project/overlay authority must not admit repair")
	}
	ambiguous := rules.EvalContext{EvalContext: conditions.EvalContext{
		OverlayRootPaths: []string{root},
	}}
	if isOverlayRemediationWrite(ambiguous, writer, map[string]any{"path": relFormat}) {
		t.Fatal("relative target without bound ProjectDir must not admit repair")
	}

	// Symlink inside the active overlay pointing outside the root must deny.
	overlayDir := settingsoverlay.Dir(root)
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		t.Fatalf("mkdir overlay dir: %v", err)
	}
	outsideFile := filepath.Join(outside, "escaped.yaml")
	if err := os.WriteFile(outsideFile, []byte("x: 1\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	linkPath := filepath.Join(overlayDir, settingsoverlay.FormatFileName)
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Fatalf("symlink format file: %v", err)
	}
	if isOverlayRemediationWrite(eval, writer, map[string]any{"path": relFormat}) {
		t.Fatal("symlinked overlay file pointing outside root must not be admitted as repair")
	}
}
