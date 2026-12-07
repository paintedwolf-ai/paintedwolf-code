package evidence_test

import (
	"io/fs"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestMintedKindsTUIFollowsCommandExternalExecReach(t *testing.T) {
	b, err := evidence.LoadBinding()
	testutil.FailErr(t, "load binding", err)

	for _, tc := range []struct {
		name string
		held map[string]bool
		want bool
	}{
		{
			name: "empty held set",
			held: map[string]bool{},
			want: false,
		},
		{
			name: "command read only",
			held: map[string]bool{"command": true},
			want: false,
		},
		{
			name: "command with mutation only",
			held: map[string]bool{"command": true, toolcontract.ReachCommandMutation: true},
			want: false,
		},
		{
			name: "command with network egress only",
			held: map[string]bool{"command": true, toolcontract.ReachCommandNetworkEgress: true},
			want: false,
		},
		{
			name: "command with external exec",
			held: map[string]bool{"command": true, toolcontract.ReachCommandExternalExec: true},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, err := b.MintedKinds(tc.held)
			testutil.FailErr(t, "MintedKinds", err)
			if minted["tui"] != tc.want {
				t.Fatalf("MintedKinds(%v)[tui] = %t, want %t", tc.held, minted["tui"], tc.want)
			}
		})
	}
}

func TestMintedKindsMintedForProperty(t *testing.T) {
	b, err := evidence.LoadBinding()
	testutil.FailErr(t, "load binding", err)

	mintedFor := b.KindMintedForMap()
	if len(mintedFor) == 0 {
		t.Fatal("expected at least one kind declaring minted_for in the loaded catalog")
	}

	allDeclared := map[string]bool{}
	for _, tool := range b.DeclaredToolNames() {
		allDeclared[tool] = true
	}
	for _, dir := range []config.Rel{config.ToolSchemasDir, config.PlatformTools.Join("operation-schemas")} {
		ents, err := fs.ReadDir(config.Source(), dir.String())
		testutil.FailErr(t, "read schema dir "+dir.String(), err)
		for _, ent := range ents {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
				continue
			}
			stem := strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")
			allDeclared[stem] = true
		}
	}

	kinds := make([]string, 0, len(mintedFor))
	for kind := range mintedFor {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)

	for _, kind := range kinds {
		tool := mintedFor[kind]
		t.Run(kind, func(t *testing.T) {
			minted, err := b.MintedKinds(map[string]bool{tool: true})
			testutil.FailErr(t, "MintedKinds with declared tool", err)
			if !minted[kind] {
				t.Fatalf("MintedKinds({%s: true})[%s] = false, want true", tool, kind)
			}

			withoutTool := make(map[string]bool, len(allDeclared))
			for other := range allDeclared {
				if other != tool {
					withoutTool[other] = true
				}
			}
			mintedWithout, err := b.MintedKinds(withoutTool)
			testutil.FailErr(t, "MintedKinds without declared tool", err)
			if mintedWithout[kind] {
				t.Fatalf("MintedKinds(all other tools without %s)[%s] = true, want false", tool, kind)
			}
		})
	}
}

func TestLoadBindingRejectsUnknownMintedForTool(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.EvidenceKinds: strings.Join([]string{
			"evidence_kinds:",
			"  host_event: { shape: structured_event, minted_for: not_a_declared_tool }",
			"tools: {}",
		}, "\n") + "\n",
	})
	if _, err := evidence.LoadBinding(); err == nil {
		t.Fatal("expected unknown minted_for tool validation error")
	}
}
