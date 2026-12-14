package toolvocab

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Two skills sharing name, description, host_resources, and body on the same
// reader must not collide in skillOfferedForReaderCache when they differ only
// in paintedwolf.any_of_tools.
func TestSkillToolsOfferedForReaderKeysPaintedWolfAnyOfTools(t *testing.T) {
	t.Parallel()
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "command effects", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID:             "worker",
			Tools:          map[string]bool{"command": true, "secret_generate": true},
			CommandEffects: effects,
		}},
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Offered:   []string{"command"},
		Declared:  true,
	})
	testutil.FailErr(t, "reader", err)
	if !reader.Valid() || reader.Fingerprint() == "" {
		t.Fatalf("expected valid reader with non-empty fingerprint, got valid=%t fp=%q", reader.Valid(), reader.Fingerprint())
	}

	makeSkill := func(name, anyOf string) skills.Skill {
		return skills.Skill{
			Name:        name,
			Description: "Shared description",
			Body:        "Shared procedure body.",
			Metadata:    map[string]string{"paintedwolf.any_of_tools": anyOf},
		}
	}

	t.Run("admitted_then_excluded", func(t *testing.T) {
		const name = "cache-key-order-admitted-first"
		if !SkillToolsOfferedForReader(makeSkill(name, "command"), reader) {
			t.Fatal("expected skill requiring offered command to be admitted")
		}
		if SkillToolsOfferedForReader(makeSkill(name, "secret_generate"), reader) {
			t.Fatal("excluded skill requiring unoffered secret_generate reused cached admission from command variant")
		}
	})

	t.Run("excluded_then_admitted", func(t *testing.T) {
		const name = "cache-key-order-excluded-first"
		if SkillToolsOfferedForReader(makeSkill(name, "secret_generate"), reader) {
			t.Fatal("expected skill requiring unoffered secret_generate to be excluded")
		}
		if !SkillToolsOfferedForReader(makeSkill(name, "command"), reader) {
			t.Fatal("admitted skill requiring offered command reused cached exclusion from secret_generate variant")
		}
	})
}
