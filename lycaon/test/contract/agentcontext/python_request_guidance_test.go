package contract

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestPythonRequestGuidanceAtBothEntries(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load stock guidance", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(contractcheck.BundledPromptEngineForRoot(t)))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	codes := []string{
		"COMMAND_EFFECT_NOT_ALLOWED", "HTTP_REQUEST_FAILED", "HTTP_REQUEST_HEADER_CONTROLLED", "HTTP_REQUEST_HOST_DENIED",
		"OUTBOUND_SECRET_DENIED", "OUTBOUND_SECRET_SCREEN_FAILED", "SANDBOX_LOOPBACK_CONNECT_DENIED", "SANDBOX_TRY_LOOPBACK_CONNECT",
		"SECRET_REFERENCE_AGENT_USE_EXPIRED", "SECRET_REFERENCE_NOT_FOUND", "SECRET_REFERENCE_NOT_RESOLVED",
		"SECRET_REFERENCE_OUTSIDE_SINK", "SECRET_REFERENCE_OUT_OF_SCOPE", "SECRET_REFERENCE_REVOKED",
	}
	for _, code := range codes {
		entry := cfg.HintCodes[code]
		t.Run(code, func(t *testing.T) {
			seen := map[string]bool{}
			for _, scenario := range entry.Scenarios {
				if !strings.HasPrefix(scenario.ID, "python_request") && !strings.HasPrefix(scenario.ID, "pytest_request") && scenario.ID != "pytest_non_request" && scenario.ID != "python_non_request" && scenario.ID != "printed" && scenario.ID != "pytest" {
					continue
				}
				t.Run(scenario.ID, func(t *testing.T) {
					vars := guidance.ScenarioVars(entry, scenario)
					tool, _ := vars["tool"].(string)
					seen[tool] = true
					text, err := formatter.Format(t.Context(), code, vars)
					contractcheck.FailErr(t, "format Python guest scenario", err)
					for _, want := range scenario.ExpectContains {
						if !strings.Contains(text, want) {
							t.Errorf("missing %q", want)
						}
					}
					if strings.HasPrefix(scenario.ID, "python_request") || strings.HasPrefix(scenario.ID, "pytest_request") {
						native := maps.Clone(vars)
						native["tool"] = "command"
						native["python_guest"], native["python_http_request"] = false, false
						control, err := formatter.Format(t.Context(), code, native)
						contractcheck.FailErr(t, "format native control", err)
						distinct := false
						for _, want := range scenario.ExpectContains {
							if !strings.Contains(control, want) {
								distinct = true
							}
						}
						if !distinct {
							t.Fatal("every expected Python phrase also appears in the native control")
						}
					}
					if scenario.ID == "python_non_request" || scenario.ID == "pytest_non_request" {
						for _, phrase := range []string{"requests call", "requests payload", "requests.get(", "requests interface", "blocked network dependency"} {
							if strings.Contains(strings.ToLower(text), phrase) {
								t.Errorf("non-HTTP stop rendered %q", phrase)
							}
						}
					}
					if strings.Contains(text, "capability_request") {
						t.Error("Python guest guidance requested an unavailable argument")
					}
					t.Logf("rendered %s on %s:\n%s", code, tool, text)
				})
			}
			if !seen["python"] || !seen["command"] {
				t.Error("expected both Python and command pytest scenarios")
			}
		})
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
