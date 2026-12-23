package oar

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func bundledDeclarationBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "lycaon", "config", "packs", "painted-wolf",
		"platform", "host", "anchors", "oar-profile.yaml"))
	testutil.FailErr(t, "read declaration", err)
	return raw
}

// Every anchor the declaration invokes resolves to a lifecycle stage, by its
// local id and by any core id mapped to it.
func TestStageFromAnchorCoversEveryDeclaredAnchor(t *testing.T) {
	ensureCatalog(t)
	d := InstalledEngineDeclaration()
	anchors := append([]string(nil), d.HostAnchors...)
	for core, local := range d.ProfileMap.Core {
		anchors = append(anchors, core, local)
	}
	for _, anchor := range anchors {
		if stage := StageFromAnchor(anchor); !stages[stage] {
			t.Errorf("StageFromAnchor(%q) = %q, want a lifecycle stage", anchor, stage)
		}
	}
}

// Dropping any anchor's stage, or naming a stage outside the vocabulary,
// refuses the declaration.
func TestDeclarationRefusesUnstagedAnchor(t *testing.T) {
	ensureCatalog(t)
	raw := string(bundledDeclarationBytes(t))
	d := InstalledEngineDeclaration()
	for anchor, stage := range d.AnchorStages {
		line := fmt.Sprintf("\n  %s: %s\n", anchor, stage)
		if !strings.Contains(raw, line) {
			t.Fatalf("declaration has no anchor_stages line for %s", anchor)
		}
		for name, replacement := range map[string]string{"unstaged": "\n", "unknown_stage": fmt.Sprintf("\n  %s: nope\n", anchor)} {
			t.Run(anchor+"/"+name, func(t *testing.T) {
				if _, err := ParseEngineDeclaration([]byte(strings.Replace(raw, line, replacement, 1))); err == nil || !strings.Contains(err.Error(), anchor) {
					t.Fatalf("err = %v, want a refusal naming %s", err, anchor)
				}
			})
		}
	}
}

func TestDeclarationRefusesStageForUndeclaredAnchor(t *testing.T) {
	ensureCatalog(t)
	raw := strings.Replace(string(bundledDeclarationBytes(t)), "\nanchor_stages:\n", "\nanchor_stages:\n  undeclared.anchor: pre_invoke\n", 1)
	if _, err := ParseEngineDeclaration([]byte(raw)); err == nil || !strings.Contains(err.Error(), "undeclared.anchor") {
		t.Fatalf("err = %v, want a refusal naming undeclared.anchor", err)
	}
}
