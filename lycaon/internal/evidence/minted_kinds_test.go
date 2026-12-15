package evidence_test

import (
	"fmt"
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
	for _, tool := range mintedFor {
		allDeclared[tool] = true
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

func TestLoadBindingMintedForValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tool    string
		wantErr bool
	}{
		{name: "declared tool loads and mints", tool: "watch", wantErr: false},
		{name: "unknown tool rejected", tool: "not_a_declared_tool", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configtest.Overlay(t, map[config.Rel]string{
				config.EvidenceKinds: strings.Join([]string{
					"evidence_kinds:",
					fmt.Sprintf("  host_event: { shape: structured_event, minted_for: %s }", tc.tool),
					"tools: {}",
				}, "\n") + "\n",
			})
			b, err := evidence.LoadBinding()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadBinding(minted_for=%q) = nil error, want validation error", tc.tool)
				}
				return
			}
			testutil.FailErr(t, "LoadBinding", err)
			minted, err := b.MintedKinds(map[string]bool{tc.tool: true})
			testutil.FailErr(t, "MintedKinds", err)
			if !minted["host_event"] {
				t.Fatalf("MintedKinds({%s: true})[host_event] = false, want true", tc.tool)
			}
		})
	}
}

func TestMintedKindsRecallVariantsFollowViewReach(t *testing.T) {
	b, err := evidence.LoadBinding()
	testutil.FailErr(t, "load binding", err)

	for _, tc := range []struct {
		name           string
		held           map[string]bool
		wantScan       bool
		wantProvenance bool
	}{
		{
			name:           "recall without view reach marks",
			held:           map[string]bool{"recall": true},
			wantScan:       false,
			wantProvenance: false,
		},
		{
			name:           "recall with workflow.review only",
			held:           map[string]bool{"recall": true, toolcontract.RecallViewReachKey("workflow.review"): true},
			wantScan:       false,
			wantProvenance: false,
		},
		{
			name:           "recall with scan.findings",
			held:           map[string]bool{"recall": true, toolcontract.RecallViewReachKey("scan.findings"): true},
			wantScan:       true,
			wantProvenance: false,
		},
		{
			name:           "recall with source.history",
			held:           map[string]bool{"recall": true, toolcontract.RecallViewReachKey("source.history"): true},
			wantScan:       false,
			wantProvenance: true,
		},
		{
			name:           "scan_pack without recall",
			held:           map[string]bool{"scan_pack": true},
			wantScan:       true,
			wantProvenance: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, err := b.MintedKinds(tc.held)
			testutil.FailErr(t, "MintedKinds", err)
			if minted["scan"] != tc.wantScan || minted["provenance"] != tc.wantProvenance {
				t.Fatalf("MintedKinds(%v) scan=%t provenance=%t, want scan=%t provenance=%t",
					tc.held, minted["scan"], minted["provenance"], tc.wantScan, tc.wantProvenance)
			}
		})
	}
}
