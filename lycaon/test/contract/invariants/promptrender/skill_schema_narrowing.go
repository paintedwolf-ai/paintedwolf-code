package promptrender

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

// narrowingState is one stock profile under one combination of the host facts
// that select schema projection options: ask mode and hidden external command
// execution; rendered prints vars with sorted keys for comparison.
type narrowingState struct {
	label    string
	profile  string
	reader   prompts.Reader
	schemas  string
	vars     map[string]any
	rendered string
}

// verifyWarmColdSkillSchemaNarrowing checks that skill surfaces cached by
// reader fingerprint stay correct when the host narrows a turn's schemas.
// Every reader the host projects for a stock profile must carry a fingerprint
// that separates its projected schemas and skill variables from every other
// projection, so a surface cached for one projection never answers another.
func verifyWarmColdSkillSchemaNarrowing(stock *Stock, loaded []skills.Skill, audit *SkillSurfaceAudit) error {
	var resourceSkills []skills.Skill
	for i := range loaded {
		if strings.TrimSpace(loaded[i].Metadata["host_resources"]) != "" {
			resourceSkills = append(resourceSkills, loaded[i])
		}
	}
	if len(resourceSkills) == 0 {
		return fmt.Errorf("missing host-resource skills for schema projection")
	}

	var states []narrowingState
	for _, profile := range stock.Profiles {
		all := make(map[string]bool, len(profile.Tools))
		for name, enabled := range profile.Tools {
			if enabled {
				all[name] = true
			}
		}
		offered := readerDeclaredOffer(stock.Profiles, profile.ID, nil, all)
		for _, mode := range api.AllSessionModeValues() {
			for _, externalHidden := range []bool{false, true} {
				label := fmt.Sprintf("%s:mode=%q:external_hidden=%t", profile.ID, mode, externalHidden)
				reader, err := prompts.NewReader(prompts.HostFacts{
					SessionMode:           string(mode),
					Profiles:              stock.Profiles,
					Schemas:               stock.Schemas,
					RootCount:             1,
					HasGit:                true,
					WorkerLeg:             profile.ID != prompts.CoordinatorProfileID,
					WebSearch:             true,
					CommandExternalHidden: externalHidden,
				}, prompts.TurnProjection{ProfileID: profile.ID, Offered: offered, Declared: true})
				if err != nil {
					return fmt.Errorf("narrowing reader %s: %w", label, err)
				}
				schemas, err := projectedSchemaSnapshot(reader)
				if err != nil {
					return fmt.Errorf("narrowing schemas %s: %w", label, err)
				}
				vars, err := prompts.SkillVars(reader)
				if err != nil {
					return fmt.Errorf("narrowing skill variables %s: %w", label, err)
				}
				states = append(states, narrowingState{label: label, profile: profile.ID, reader: reader, schemas: schemas, vars: vars, rendered: fmt.Sprint(vars)})
			}
		}
	}

	narrowed := false
	for i := range states {
		for j := i + 1; j < len(states); j++ {
			a, b := states[i], states[j]
			differs := a.schemas != b.schemas || a.rendered != b.rendered
			if a.profile == b.profile && differs {
				narrowed = true
			}
			if differs && a.reader.Fingerprint() == b.reader.Fingerprint() {
				audit.Violations = append(audit.Violations, fmt.Sprintf("schema narrowing: %s and %s project different schemas or skill variables under one reader fingerprint", a.label, b.label))
			}
			audit.WarmColdNarrowingChecks++
		}
	}
	if !narrowed {
		audit.Violations = append(audit.Violations, "schema narrowing: no host fact changed a stock profile's projected schemas or skill variables")
	}

	// The cached admission must agree with each reader's own uncached facts: a
	// host-resource skill needs an offered tool whose schema accepts the field.
	for _, st := range states {
		runners, _ := st.vars["runner_host_resources_tools"].([]string)
		for _, sk := range resourceSkills {
			if len(runners) == 0 && toolvocab.SkillToolsOfferedForReader(sk, st.reader) {
				audit.Violations = append(audit.Violations, fmt.Sprintf("schema narrowing: host resource skill %s admitted for %s, whose schemas accept no host resources", sk.Name, st.label))
			}
		}
	}
	return nil
}

// projectedSchemaSnapshot is a stable rendering of every schema a reader
// projects for its offered and requestable tools.
func projectedSchemaSnapshot(reader prompts.Reader) (string, error) {
	names := append(reader.Offered(), reader.Requestable()...)
	slices.Sort(names)
	names = slices.Compact(names)
	projected := make(map[string]map[string]any, len(names))
	for _, name := range names {
		projected[name] = reader.ProjectedSchema(name)
	}
	data, err := json.Marshal(projected)
	return string(data), err
}
