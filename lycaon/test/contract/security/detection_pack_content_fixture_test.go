package contract

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"gopkg.in/yaml.v3"
)

func contractToolEvent(
	tool, command, projectDir string,
	contained bool,
	egressMode, sessionID string,
	targetFiles ...string,
) detectionpack.Event {
	return detectionpack.NewEvent(detectionpack.ActionObservation{
		Tool:        tool,
		CommandLine: command,
		ProjectDir:  projectDir,
		SessionID:   sessionID,
		Boundary:    hitl.Contained{FSJailed: contained, Egress: egressMode},
		// A rule may match the paths an action names rather than its argv; a
		// fixture that declares target_files is exercising exactly that.
		TargetFiles: targetFiles,
	})
}

var bundledDetectionCatalog = sync.OnceValues(func() (*detectionpack.Catalog, error) {
	packs, err := resolveStockDetectionPacks(context.Background())
	if err != nil {
		return nil, err
	}
	return detectionpack.LoadCatalog(detectionpack.Input{Contributed: packs})
})

func loadBundledDetectionCatalog(t *testing.T) *detectionpack.Catalog {
	t.Helper()
	catalog, err := bundledDetectionCatalog()
	testutil.FailErr(t, "load bundled detection catalog", err)
	return catalog
}

func contractFixtureMatchesRule(
	pack detectionpack.Pack,
	rule detectionpack.Rule,
	fixture detectionpack.FixtureCase,
	semantics *detectionpack.ActionSemanticsCatalog,
) bool {
	source := detectionpack.NewGateSource(detectionpack.NewMatcher(&detectionpack.Catalog{Packs: []detectionpack.Pack{{
		ID: pack.ID, Enabled: true, Rules: []detectionpack.Rule{rule},
	}}}), semantics)
	action := fixture.ProposedAction("s", "contract-fixture")
	if detectionpack.EffectFromTags(rule.Tags).MintsCredential {
		hit, ok := source.MintedCredentialRule(action)
		return ok && hit.RuleID == rule.ID
	}
	hit, ok := source.MatchAction(action, "strict")
	return ok && hit.RuleID == rule.ID
}

func TestContractAndRehearsalPreserveCommandAndMetadataRegardlessOfOrder(t *testing.T) {
	t.Parallel()
	const ruleYAML = `
title: Combined command and metadata fixture rule
id: 9f48e66e-1c7a-4b4e-8d19-28c254e6b101
description: Synthetic rule matching both command text and nested metadata arguments.
status: test
logsource:
  product: lycaon
  service: tool_exec
detection:
  selection_cmd:
    CommandLine|contains: 'demo-action --apply'
  selection_meta:
    ToolArg|contains: 'meta.env=prod'
  condition: selection_cmd and selection_meta
level: high
`
	rule, err := detectionpack.ParseRule([]byte(ruleYAML))
	testutil.FailErr(t, "parse synthetic rule", err)
	rule.Slug = "combined-fixture-order"
	pack := detectionpack.Pack{ID: "synthetic-order-pack", Enabled: true, Rules: []detectionpack.Rule{rule}}

	// Two YAML key orders carrying both command and nested metadata args.
	caseA := `
tool: command
command: "demo-action --apply"
args:
  meta:
    env: prod
    region: us-east
`
	caseB := `
args:
  meta:
    region: us-east
    env: prod
command: "demo-action --apply"
tool: command
`
	var fxA, fxB detectionpack.FixtureCase
	testutil.FailErr(t, "unmarshal caseA", yaml.Unmarshal([]byte(caseA), &fxA))
	testutil.FailErr(t, "unmarshal caseB", yaml.Unmarshal([]byte(caseB), &fxB))

	for name, fx := range map[string]detectionpack.FixtureCase{"command-first": fxA, "args-first": fxB} {
		if !contractFixtureMatchesRule(pack, rule, fx, nil) {
			t.Fatalf("%s: contractFixtureMatchesRule did not match fixture with command + nested args", name)
		}
		corpus := detectionpack.FixtureCorpus{
			Fixtures: []detectionpack.FixtureRow{{
				Rule:     "combined-fixture-order",
				Positive: []detectionpack.FixtureCase{fx},
				Negative: []detectionpack.FixtureCase{{
					Tool:    "command",
					Command: "demo-action --apply",
					Args:    map[string]any{"meta": map[string]any{"env": "dev"}},
				}},
			}},
		}
		if findings := detectionpack.Rehearse(pack, corpus, nil); len(findings) != 0 {
			t.Fatalf("%s: Rehearse failed: %+v", name, findings)
		}
	}
}

func contractEgressEvent(host string) detectionpack.EgressEvent {
	return detectionpack.NewEgressEvent(detectionpack.EgressObservation{
		DestinationHostname: host,
		DestinationPort:     443,
		Transport:           "http_connect",
		SessionID:           "s",
		ActionID:            "contract-action",
		Origin:              "confined_proxy",
		DecisionStage:       "pre_dial",
	})
}

type stubConfineEgressDetection struct {
	match confine.EgressDetectionCitation
	ok    bool
}

func (s stubConfineEgressDetection) Match(confine.EgressDetectionObservation) (confine.EgressDetectionCitation, bool) {
	return s.match, s.ok
}

func (s stubConfineEgressDetection) Escalates(match confine.EgressDetectionCitation, posture gate.Posture) bool {
	return detectionpack.Escalates(detectionpack.Level(match.Level), posture)
}

func readRuleYAML(t *testing.T, rel config.Rel) map[string]any {
	t.Helper()
	data, err := config.Read(rel)
	testutil.FailErr(t, "read "+rel.String(), err)
	var raw map[string]any
	testutil.FailErr(t, "parse "+rel.String(), yaml.Unmarshal(data, &raw))
	return raw
}

func yamlStringList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func detectionSchemaFields(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "schemas", "detection-rule.schema.json"))
	contractcheck.FailErr(t, "read detection rule schema", err)
	var doc struct {
		Fields map[string][]string `json:"x-paintedwolf-fields-by-service"`
	}
	contractcheck.FailErr(t, "decode detection rule schema", json.Unmarshal(raw, &doc))
	return doc.Fields
}

func fieldSet(fields []string) map[string]struct{} {
	out := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		out[field] = struct{}{}
	}
	return out
}
