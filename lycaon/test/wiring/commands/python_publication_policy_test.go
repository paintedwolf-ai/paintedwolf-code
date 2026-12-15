package commands

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReferencePublicationRespectsSessionPolicies(t *testing.T) {
	for _, block := range []string{"", oar.AnchorToolPost, oar.AnchorReferencePublication} {
		t.Run("block="+block, func(t *testing.T) {
			run, ref := pythonRecordSession(t)
			mgr := run.h.Sessions.Manager
			pipeline := mgr.ToolPolicy.Pipeline
			post := &oar.Rule{
				SpecVersion: "1.0", ID: "OBSERVED_PLACES", Namespace: "project", Kind: oar.KindPolicy, Anchor: oar.AnchorToolPost,
				When:          "size(paintedwolf.secret_unresolved_places) > 0",
				RequiresFacts: []string{"paintedwolf.secret_unresolved_places"},
				Effect:        oarcore.EffectWarn, Enforcement: "enforce", OnError: "fail_closed",
				OnFire: []oar.OnFireAction{oar.OnFireIncrementCounter}, Copy: oar.Copy{What: "Published references"},
			}
			publication := &oar.Rule{
				SpecVersion: "1.0", ID: "REVIEW_PUBLICATION", Namespace: "project", Kind: oar.KindPolicy, Anchor: oar.AnchorReferencePublication,
				Effect: oarcore.EffectAllow, Enforcement: "enforce", OnError: "fail_closed",
				OnFire: []oar.OnFireAction{oar.OnFireIncrementCounter}, Copy: oar.Copy{What: "Reference publication policy"},
			}
			for _, rule := range []*oar.Rule{post, publication} {
				if rule.Anchor == block {
					rule.Effect = oarcore.EffectBlock
				}
			}
			rules := append([]*oar.Rule{post, publication}, mgr.Catalog.ViewForSessionID(t.Context(), run.session).Rules.All()...)
			scoped := oar.NewRuleSet(rules)
			pipeline.SetRuleSetFor(func(ctx context.Context, sessionID string) *oar.RuleSet {
				if sessionID == run.session {
					return scoped
				}
				return nil
			})
			out := runRecordSteps(t, run, recordScript("import os\nv=os.environ['GRAFANA_PASS']\nprint(v)\nprint(v)"))[0]
			for _, rule := range []*oar.Rule{post, publication} {
				want := int64(1)
				if block == post.Anchor && rule == publication {
					want = 0
				}
				if n := pipeline.Counters().Get(run.session, rule.Qualified(), oar.CounterFire); n != want {
					t.Fatalf("%s fired %d times, expected %d", rule.Anchor, n, want)
				}
			}
			if block == "" {
				if out.Outcome != api.ToolResultOutcomeCompleted || len(out.Feedback) != 2 || out.Feedback[0].Code != post.ID || out.Feedback[1].Code != toolrejection.SecretReferenceNotResolvedCode || !strings.Contains(out.Content, ref) {
					t.Fatal("expected session and publication advisories with the original output")
				}
				return
			}
			code := post.ID
			if block == publication.Anchor {
				code = publication.ID
			}
			if out.Outcome != api.ToolResultOutcomeRejected || len(out.Feedback) != 1 || out.Feedback[0].Code != code || strings.Contains(out.Content, ref) || strings.Contains(out.Content, toolrejection.SecretReferenceNotResolvedCode) {
				t.Fatal("replacement did not supersede the published result and advisory")
			}
		})
	}
}
