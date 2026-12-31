package extpacks_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

// A pack written for Painted Wolf 1.0.2 keeps loading: its OAR 1.0 candidate
// rules are read in the OAR 1.0 shape, and a rule OAR 1.0 cannot express is
// refused on its own while the rest of the pack loads.
func TestInventoryReadsCandidateRulesAndRefusesOnlyTheUnconvertible(t *testing.T) {
	packRoot := t.TempDir()
	extpackstest.WriteMinimalPack(t, packRoot, "acme/rules", 1)
	policy := filepath.Join(packRoot, "policy")
	testutil.FailErr(t, "create policy", os.MkdirAll(policy, 0o755))
	rules := map[string]string{
		"KEEP.yaml":   "oar: '1.0'\nid: ACME_KEEP\nkind: policy\nanchor: tool.rejected\nwhen: 'true'\neffect: warn\n",
		"REDACT.yaml": "oar: '1.0'\nid: ACME_REDACT\nkind: policy\nanchor: tool.post_invoke\neffect: transform\n",
	}
	for name, body := range rules {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(policy, name), []byte(body), 0o600))
	}
	pc, err := extpacks.InventoryPack(extpacks.Pack{ID: "acme/rules", Root: extpacks.OnDisk(packRoot)}, extpacks.Manifest{ID: "acme/rules"})
	testutil.FailErr(t, "InventoryPack", err)
	var kept bool
	for _, u := range pc.Units {
		if u.ID == extpacks.PolicyUnitID("ACME_KEEP") {
			kept = strings.Contains(string(u.Content), `spec_version: "1.0"`) && strings.Contains(string(u.Content), "on: tool.rejected")
		}
		if strings.Contains(u.ID, "REDACT") {
			t.Fatalf("an unconvertible rule was published as %s", u.ID)
		}
	}
	if !kept {
		t.Fatalf("the candidate rule was not published in the OAR 1.0 shape: %+v", pc.Units)
	}
	var refused bool
	for _, d := range pc.Diagnostics {
		refused = refused || d.Code == extpacks.DiagPolicyCandidateRefused && strings.Contains(d.Message, "REDACT.yaml") && strings.Contains(d.Message, "transform")
	}
	if !refused {
		t.Fatalf("no refusal naming the file: %+v", pc.Diagnostics)
	}
}

func TestInventoryRefusesMultiDocumentCandidateRuleWithoutModifyingFile(t *testing.T) {
	packRoot := t.TempDir()
	extpackstest.WriteMinimalPack(t, packRoot, "acme/multi", 1)
	policy := filepath.Join(packRoot, "policy")
	testutil.FailErr(t, "create policy", os.MkdirAll(policy, 0o755))

	multiBody := "oar: '1.0'\nid: ACME_ONE\nkind: policy\nanchor: tool.rejected\nwhen: 'true'\neffect: warn\n---\noar: '1.0'\nid: ACME_TWO\nkind: policy\nanchor: tool.rejected\nwhen: 'true'\neffect: block\n"
	leadingBody := "---\noar: '1.0'\nid: ACME_LEADING\nkind: policy\nanchor: tool.rejected\nwhen: 'true'\neffect: warn\n"
	multiPath := filepath.Join(policy, "MULTI.yaml")
	leadingPath := filepath.Join(policy, "LEADING.yaml")
	testutil.FailErr(t, "write MULTI.yaml", os.WriteFile(multiPath, []byte(multiBody), 0o600))
	testutil.FailErr(t, "write LEADING.yaml", os.WriteFile(leadingPath, []byte(leadingBody), 0o600))

	pc, err := extpacks.InventoryPack(extpacks.Pack{ID: "acme/multi", Root: extpacks.OnDisk(packRoot)}, extpacks.Manifest{ID: "acme/multi"})
	testutil.FailErr(t, "InventoryPack", err)

	var keptLeading bool
	for _, u := range pc.Units {
		if u.ID == extpacks.PolicyUnitID("ACME_LEADING") {
			keptLeading = strings.Contains(string(u.Content), `spec_version: "1.0"`)
		}
		if strings.Contains(u.ID, "ACME_ONE") || strings.Contains(u.ID, "ACME_TWO") || strings.Contains(u.ID, "MULTI") {
			t.Fatalf("multi-document candidate rule was published as %s", u.ID)
		}
	}
	if !keptLeading {
		t.Fatalf("leading-separator candidate rule was not published: %+v", pc.Units)
	}
	var refused bool
	for _, d := range pc.Diagnostics {
		if d.Code == extpacks.DiagPolicyCandidateRefused && strings.Contains(d.Message, "MULTI.yaml") && strings.Contains(d.Message, "multiple YAML documents") {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("no multi-document refusal diagnostic: %+v", pc.Diagnostics)
	}
	gotMulti, err := os.ReadFile(multiPath)
	testutil.FailErr(t, "read MULTI.yaml", err)
	if string(gotMulti) != multiBody {
		t.Fatalf("MULTI.yaml bytes changed on disk")
	}
}
