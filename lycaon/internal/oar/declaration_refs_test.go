package oar

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnreferencedDeclaredFactsFlagsUnboundEvenWhenMentionedInText(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	module := filepath.Join(root, "lycaon")
	anchors := filepath.Join(module, "config", "packs", "painted-wolf", "platform", "host", "anchors")
	testutil.FailErr(t, "create anchors directory", os.MkdirAll(anchors, 0o755))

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
host_anchors:
  - tool.rejected
anchor_stages:
  tool.pre_invoke: pre_invoke
  tool.handler: tool_handler
  tool.post_invoke: post_tool
  coordinator.post_turn: post_turn
  worker.finalize: finalize
  content.input: pre_invoke
  tool.rejected: post_tool
activity_window: 16
detectors: []
expression_nodes_max: 256
host_facts:
  - name: paintedwolf.review_reason
    type: string
    review_detail: reason
  - name: paintedwolf.audited_orphan
    type: bool
  - name: paintedwolf.can_ask_user
    type: bool
`
	testutil.FailErr(t, "write profile", os.WriteFile(filepath.Join(anchors, "oar-profile.yaml"), []byte(profile), 0o600))

	// Mention the unbound orphan fact in policy text, Go comments, and Markdown
	// documentation. None of these textual mentions may satisfy a missing
	// compiled production binding.
	policy := filepath.Join(module, "config", "packs", "painted-wolf", "platform", "policy")
	testutil.FailErr(t, "create policy directory", os.MkdirAll(policy, 0o755))
	testutil.FailErr(t, "write policy text", os.WriteFile(filepath.Join(policy, "CONSUMER.yaml"), []byte("when: paintedwolf.audited_orphan == true\n"), 0o600))

	docsDir := filepath.Join(root, "docs")
	testutil.FailErr(t, "create docs directory", os.MkdirAll(docsDir, 0o755))
	testutil.FailErr(t, "write docs mention", os.WriteFile(filepath.Join(docsDir, "guide.md"), []byte("Mentions paintedwolf.audited_orphan in docs.\n"), 0o600))

	got, err := UnreferencedDeclaredFacts(module)
	testutil.FailErr(t, "UnreferencedDeclaredFacts failed", err)
	if len(got) != 1 || got[0] != "paintedwolf.audited_orphan" {
		t.Fatalf("unbound = %q, want [paintedwolf.audited_orphan]", got)
	}
}
