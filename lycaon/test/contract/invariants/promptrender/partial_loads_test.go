package promptrender

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// Loading a tool changes exactly one deferred choice, regardless of order.
func TestPartialLoadDetectsCollateralChanges(t *testing.T) {
	before := []string{"secret_generate", "secret_list", "secret_revoke"}
	for _, name := range before {
		others := slices.DeleteFunc(slices.Clone(before), func(s string) bool { return s == name })
		if err := checkTransition("valid", name, before, []string{"request_tools", name}, others); err != nil {
			t.Error(err)
		}
		for _, bad := range []struct {
			kind              string
			offered, deferred []string
		}{
			{"wrong tool", []string{others[0]}, []string{name, others[1]}},
			{"still deferred", []string{name}, before},
			{"peer lost", []string{name}, others[:1]},
			{"peer promoted", []string{name, others[0]}, others[1:]},
		} {
			if checkTransition(bad.kind, name, before, bad.offered, bad.deferred) == nil {
				t.Errorf("%s: accepted %s", name, bad.kind)
			}
		}
	}
}

// Removing data from a later skill must fail even after an earlier skill
// with resources has rendered successfully.
func TestSkillInjectionCoverageAcrossCatalogOrder(t *testing.T) {
	stock, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "load stock", err)
	reader, err := toolvocabtest.ReaderHolding(map[string]bool{"skills_read": true, "secret_generate": true})
	contractcheck.FailErr(t, "build skill reader", err)
	auth := hoststate.TurnAuthority{
		Reader:  reader,
		Offered: []string{"skills_read", "secret_generate"},
		Plan:    toolsurface.Compile([]string{"skills_read"}, []string{"secret_generate"}),
	}
	roster := []skills.Skill{{Name: "one", Resources: []string{"references/first.md"}}, {Name: "two", Resources: []string{"references/second.md"}}, {Name: "three"}}
	for _, missing := range []string{"", "two", "three"} {
		bodies := map[string]string{"one": "first payload", "two": "second payload", "three": "last payload"}
		delete(bodies, missing)
		var audit SkillSurfaceAudit
		verifySkillInjections(t.Context(), prompts.NewInjectRenderer(stock.Engine()), "fixture", prompts.CoordinatorProfileID, auth, roster, bodies, &audit)
		if missing == "" {
			if len(audit.Violations) != 0 || audit.PreloadProcedureChecks != 2*len(roster) || audit.PreloadPointerChecks != len(roster) {
				t.Errorf("incomplete valid delivery: %+v", audit)
			}
		} else if len(audit.Violations) == 0 {
			t.Errorf("did not detect omitted payload for %s", missing)
		}
	}
}
