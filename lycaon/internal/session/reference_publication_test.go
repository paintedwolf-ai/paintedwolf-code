package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPublicationAndCredentialPolicyReplacement(t *testing.T) {
	const outside = toolrejection.PythonPathOutsideFoldersCode
	const refs = toolrejection.SecretReferenceNotResolvedCode
	const literal = "WEAK_CREDENTIAL_LITERAL"
	const original = "original tool result"
	for _, tc := range []struct {
		name, block string
		want        []string
	}{
		{"inline", "", []string{outside, refs, literal}},
		{"post", outside, []string{outside}},
		{"publication", refs, []string{refs}},
		{"assignment", literal, []string{literal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _ := newWeakSecretMintGuidanceManager(t)
			if tc.block != "" {
				rule, ok := mgr.ToolPolicy.Pipeline.Rules().Get(tc.block)
				if !ok {
					t.Fatalf("missing policy %s", tc.block)
				}
				rule.Effect = oarcore.EffectBlock
			}
			sess := &api.Session{ID: "publication-" + tc.name}
			args := map[string]any{"command": "htpasswd -b user password"}
			raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
				Summary:    &pythonruntime.OutsidePathSummary{Attempts: 1, Samples: []pythonruntime.OutsidePathSample{outsidePathSample("/private")}},
				FolderVars: []string{"project"},
			}).WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: "run", Places: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}}})
			out, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, "command", args, original, 1, raised)
			if !slices.Equal(facts.Codes, tc.want) || !slices.Equal(facts.Rendered, tc.want) || len(facts.Feedback) != len(tc.want) {
				t.Fatalf("delivered codes=%v rendered=%v feedback=%d", facts.Codes, facts.Rendered, len(facts.Feedback))
			}
			blocked := tc.block != ""
			if facts.ContentReplaced != blocked || facts.Succeeded() == blocked || strings.Contains(out, original) == blocked {
				t.Fatalf("replacement=%v outcome=%v", facts.ContentReplaced, facts.Outcome)
			}
			for _, code := range []string{outside, refs, literal} {
				if strings.Contains(out, code) != slices.Contains(tc.want, code) {
					t.Errorf("inconsistent delivery of %s", code)
				}
			}
		})
	}
}
