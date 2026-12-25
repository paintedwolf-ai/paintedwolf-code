package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestReferencePublicationRespectsSessionPolicies(t *testing.T) {
	for _, block := range []string{"", oar.AnchorToolPost, oar.AnchorReferencePublication} {
		t.Run("block="+block, func(t *testing.T) {
			run, ref := pythonRecordSession(t)
			mgr := run.h.Sessions.Manager
			pipeline := mgr.ToolPolicy.Pipeline
			post := &oar.Rule{
				SpecVersion: "1.0", ID: "OBSERVED_PLACES", Code: policycodetest.Declare(t, "OBSERVED_PLACES"), Namespace: "project", Kind: oar.KindPolicy, Anchor: oar.AnchorToolPost,
				When:          "size(paintedwolf.secret_unresolved_places) > 0",
				RequiresFacts: []string{"paintedwolf.secret_unresolved_places"},
				Effect:        oarcore.EffectWarn, Enforcement: "enforce", OnError: "fail_closed",
				OnFire: []oar.OnFireAction{oar.OnFireIncrementCounter}, Copy: oar.Copy{What: "Published references"},
			}
			publication := &oar.Rule{
				SpecVersion: "1.0", ID: "REVIEW_PUBLICATION", Code: policycodetest.Declare(t, "REVIEW_PUBLICATION"), Namespace: "project", Kind: oar.KindPolicy, Anchor: oar.AnchorReferencePublication,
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
			pipeline.SetRuleSetFor(func(ctx context.Context, sessionID string) (*oar.RuleSet, error) {
				if sessionID == run.session {
					return scoped, nil
				}
				return nil, nil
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
				if out.Outcome != api.ToolResultOutcomeCompleted || len(out.Feedback) != 2 || out.Feedback[0].Code != post.ID || out.Feedback[1].Code != policycode.SecretReferenceNotResolved.String() || !strings.Contains(out.Content, ref) {
					t.Fatal("expected session and publication advisories with the original output")
				}
				return
			}
			code := post.ID
			if block == publication.Anchor {
				code = publication.ID
			}
			if out.Outcome != api.ToolResultOutcomeRejected || len(out.Feedback) != 1 || out.Feedback[0].Code != code || strings.Contains(out.Content, ref) || strings.Contains(out.Content, policycode.SecretReferenceNotResolved.String()) {
				t.Fatal("replacement did not supersede the published result and advisory")
			}
		})
	}
}

func TestParkedReferencePublicationFollowsTheSettledProgram(t *testing.T) {
	clock := programtest.NewManualClock()
	run, ref := pythonRecordSession(t, wiring.WithProgramClock(clock))
	run.seed(t, "test_publication.py", fmt.Sprintf(`import os
def test_publication():
    try: os.stat(%q)
    except FileNotFoundError: pass
    print(os.environ["GRAFANA_PASS"])
`, "/"+uuid.NewString()))
	duration := toolcontract.ProgramParkThreshold + time.Second
	step := wiring.CitableStep{Command: fmt.Sprintf("pytest -q -s test_publication.py && sleep %d", int(duration.Seconds()))}
	first := runRecordSteps(t, run, step)[0]
	_, body, _, ok := hostmarker.SplitToolJSONBody(first.Content)
	var parked command.ParkedProgramResult
	if !ok || json.Unmarshal([]byte(body), &parked) != nil || parked.State != "parked" || parked.ProgramID == "" || parked.LeaseID == "" || strings.Contains(first.Content, ref) {
		t.Fatal("expected a parked lease before publication")
	}
	recordPlaces(t, first)
	testutil.WaitFor(t, "program timer", func() bool { return slices.Contains(clock.TimersDue(), duration) })
	clock.Advance(duration)
	isWake := func(m api.Message) bool {
		return m.Kind == api.MessageKindHostLoopWake && strings.Contains(m.Content, parked.ProgramID)
	}
	testutil.WaitFor(t, "settled program wake persisted", func() bool {
		messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
		testutil.FailErr(t, "read program wake", err)
		return slices.ContainsFunc(messages, isWake)
	})
	wiring.WaitForSessionIdleGate(t, run.h, t.Context(), run.session)
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read settled program", err)
	count := 0
	for _, msg := range messages {
		if !isWake(msg) {
			continue
		}
		count++
		result := decodeProgramOutcomeFromWake(t, msg.Content)
		if result.ProgramID != parked.ProgramID || result.State != "completed" || result.Status != 0 || !strings.Contains(result.Stdout, ref) || strings.Contains(msg.Content, sinkSentinel) {
			t.Fatal("settled output lost the reference or exposed managed bytes")
		}
		for _, code := range []string{policycode.SecretReferenceNotResolved.String(), toolrejection.PythonPathOutsideFoldersCode} {
			if strings.Count(msg.Content, hostmarker.CodeLine+" "+code) != 1 {
				t.Fatalf("expected one %s advisory on the wake", code)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one settled program wake, got %d", count)
	}
}
