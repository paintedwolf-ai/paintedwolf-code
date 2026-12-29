package interactions

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

func TestSameLineActionsUnderDifferentGuardsAreNotMerged(t *testing.T) {
	schemas := &toolschema.Config{
		Tools: map[string]toolschema.Entry{
			"read": {Description: "read a file"},
		},
	}
	profiles := []sandbox.ToolProfile{{
		ID:    "default",
		Tools: map[string]bool{"read": true},
	}}
	names, err := toolvocab.NewCatalog(schemas, profiles, toolvocab.Provenance{})
	if err != nil {
		t.Fatalf("toolvocab.NewCatalog: %v", err)
	}
	const body = "{% if cond_a %}`read`{% endif %}{% if cond_b %}`read`{% endif %}"
	var sites []InstructionSite
	seen := map[string]bool{}
	walkTemplateContribution(
		nil, names, prompts.ReaderFactVocabulary{}, map[string]bool{},
		"surface_prompt", "surfaces/test.md", "stock", "coordinator_surface:test", body,
		nil, nil, nil, map[string]bool{},
		func(site InstructionSite) {
			if seen[site.ID] {
				return
			}
			seen[site.ID] = true
			sites = append(sites, site)
		},
	)
	if len(sites) != 2 {
		t.Fatalf("discovered sites = %d (%+v), want 2 distinct sites for cond_a and cond_b on the same line", len(sites), sites)
	}
	gotGuards := map[string]bool{}
	for _, s := range sites {
		if len(s.Guards) != 1 {
			t.Fatalf("site %q guards = %+v, want 1 guard", s.ID, s.Guards)
		}
		gotGuards[s.Guards[0].Expression] = true
	}
	if !gotGuards["cond_a"] || !gotGuards["cond_b"] {
		t.Fatalf("guards = %v, want both cond_a and cond_b", gotGuards)
	}
}
