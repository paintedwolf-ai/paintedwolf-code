package oar

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnreferencedDeclaredFactsFlagsOrphans(t *testing.T) {
	root := t.TempDir()
	module := filepath.Join(root, "lycaon")
	anchors := filepath.Join(module, "config", "packs", "painted-wolf", "platform", "host", "anchors")
	if err := os.MkdirAll(anchors, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	profile := `host: paintedwolf
profiles: []
profile_map:
  oar_profile_version: "1.0"
  core:
    tool.pre_invoke: tool.pre_invoke
    tool.handler: tool.handler
    tool.post_invoke: tool.post_invoke
    agent.post_turn: coordinator.post_turn
    agent.finalize: worker.finalize
    model.input: content.input
  unsupported: [model.output, model.tool_result]
activity_window: 16
detectors: []
expression_nodes_max: 256
host_facts:
  - name: paintedwolf.anchor
    type: string
  - name: paintedwolf.audited_orphan
    type: bool
  - name: paintedwolf.can_ask_user
    type: bool
`
	if err := os.WriteFile(filepath.Join(anchors, "oar-profile.yaml"), []byte(profile), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	// Mentioning paintedwolf.audited_orphan in docs, comments, or rule text
	// cannot satisfy a missing production binding.
	for _, rel := range []string{
		"docs/generated/host-facts.md",
		"docs/notes.md",
		"THIRD-PARTY-NOTICES.md",
		"lycaon/internal/example_comment.go",
	} {
		path := filepath.Join(root, rel)
		testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write text reference", os.WriteFile(path, []byte("// paintedwolf.audited_orphan\n"), 0o644))
	}
	got, err := UnreferencedDeclaredFacts(module)
	testutil.FailErr(t, "UnreferencedDeclaredFacts failed", err)
	// paintedwolf.anchor and paintedwolf.can_ask_user both have live typed
	// production bindings even with zero shipped rule consumers; only the
	// unbound declaration is flagged despite textual mentions in docs and code.
	if len(got) != 1 || got[0] != "paintedwolf.audited_orphan" {
		t.Fatalf("unreferenced = %q, want [paintedwolf.audited_orphan]", got)
	}
}
