package oar

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitOperationPreconditionDecisionSelectionAndFacts(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolRejected)

	const sampleOID = "0123456789abcdef0123456789abcdef01234567"
	const rawMarker = "corrupted-marker-not-an-oid"

	cases := []struct {
		name           string
		tool           string
		data           map[string]any
		expectFactIn   string
		absentInOutput string
	}{
		{
			name:         "unresolved conflicts on stash pop",
			tool:         "git_stash",
			data:         map[string]any{"reason": "unresolved_conflicts", "path": "local.txt"},
			expectFactIn: "local.txt",
		},
		{
			name:         "interrupted merge autostash surfaces dedicated object fact",
			tool:         "git_merge",
			data:         map[string]any{"reason": "merge_autostash_in_progress", "path": "", "git_autostash_oid": sampleOID},
			expectFactIn: sampleOID,
		},
		{
			name:           "unusable merge autostash marker omits object fact and raw marker",
			tool:           "git_merge",
			data:           map[string]any{"reason": "merge_autostash_invalid", "path": "", "git_autostash_invalid": true},
			absentInOutput: rawMarker,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Invocation.Tool = tc.tool
			gc.ObservedRejectCode = "GIT_OPERATION_PRECONDITION"
			gc.PutRejectData("GIT_OPERATION_PRECONDITION", tc.data)

			res, err := p.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
			testutil.FailErr(t, "EvaluateBlock", err)
			if !res.Enforced || res.Decision == nil {
				t.Fatalf("expected enforced decision, got %#v", res)
			}
			if res.Decision.Code != "GIT_OPERATION_PRECONDITION" || res.Decision.Effect != oarcore.EffectBlock {
				t.Fatalf("decision = %+v, want block GIT_OPERATION_PRECONDITION", res.Decision)
			}
			if res.Decision.Copy["cause"] == "" || res.Decision.Copy["fix"] == "" {
				t.Fatalf("expected populated cause and fix copy, got %#v", res.Decision.Copy)
			}
			if tc.expectFactIn != "" && !strings.Contains(res.Decision.Copy["cause"], tc.expectFactIn) {
				t.Errorf("cause did not surface expected fact %q: %#v", tc.expectFactIn, res.Decision.Copy)
			}
			if tc.absentInOutput != "" {
				for k, v := range res.Decision.Copy {
					if strings.Contains(v, tc.absentInOutput) {
						t.Errorf("copy[%q] leaked raw marker %q", k, tc.absentInOutput)
					}
				}
			}
		})
	}
}
