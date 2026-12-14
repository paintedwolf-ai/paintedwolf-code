package contract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/prompts"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestGuestRefusalsBindToTheCommandSurface(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load stock guidance", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(contractcheck.BundledPromptEngineForRoot(t)))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	var guest, http bool
	for code, entry := range cfg.HintCodes {
		for _, scenario := range entry.Scenarios {
			vars := guidance.ScenarioVars(entry, scenario)
			if vars["python_guest"] != true {
				continue
			}
			facts := oarcopy.FactsFromData(vars)
			if facts["paintedwolf.command_surface"] != true || facts["paintedwolf.tool_is_program"] != true || facts["paintedwolf.python_guest"] != true {
				t.Errorf("%s/%s: guest lost its command invocation: %v", code, scenario.ID, facts)
			}
			if facts["paintedwolf.python_http_request"] == true {
				http = true
			} else {
				guest = true
			}
			_, err := formatter.Format(code, vars)
			contractcheck.FailErr(t, "format "+code+"/"+scenario.ID, err)
		}
	}
	if !guest || !http {
		t.Fatal("guest scenarios must exercise both request and non-request stops")
	}
}

func TestManagedSecretSkillVerificationWithPython(t *testing.T) {
	for _, sk := range stockSkillCorpus(t) {
		if sk.Name != managedSecretSkill {
			continue
		}
		for _, resolves := range []bool{false, true} {
			var text strings.Builder
			for _, part := range renderSkillParts(t, sk, map[string]any{"python_resolves_secrets": resolves}) {
				text.WriteString(part.Text)
				text.WriteByte('\n')
			}
			for _, native := range []string{"Printing, measuring, slicing, or comparing a secret variable is refused", "never verify by inspecting environment variables, headers, config contents, hashes, prefixes, suffixes, or lengths"} {
				if !strings.Contains(text.String(), native) {
					t.Errorf("missing native verification guidance with python_resolves_secrets=%t", resolves)
				}
			}
			if strings.Contains(text.String(), "Never print the variable to check it.") != resolves {
				t.Errorf("Python verification instruction does not match python_resolves_secrets=%t", resolves)
			}
		}
		return
	}
	t.Fatal("missing stock secret skill")
}
