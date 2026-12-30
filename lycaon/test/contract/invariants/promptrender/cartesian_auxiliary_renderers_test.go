package promptrender_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/turnnudges"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

type staticSpendClaim bool

func (s staticSpendClaim) ClaimWarning(context.Context, *api.Session, float64) bool {
	return bool(s)
}

func stockAgentCoordinatorAuth(t *testing.T) hoststate.TurnAuthority {
	t.Helper()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)
	idx := slices.IndexFunc(states, func(st hoststate.CoordinatorState) bool {
		return !st.Excluded && st.Overlay.ID == "stock" && st.SessionMode == api.SessionModeAgent
	})
	if idx < 0 {
		t.Fatalf("no stock Agent coordinator state found")
	}
	auth, err := hoststate.FreezeTurnAuthority(t.Context(), states[idx])
	contractcheck.FailErr(t, "FreezeTurnAuthority", err)
	return auth
}

// GAP-26: guidance.RenderOverlayRebaseConflictBanners and RenderOverlayParentRejectedBanners.
func TestOverlayBannerRenderersCartesianWitness(t *testing.T) {
	t.Parallel()
	auth := stockAgentCoordinatorAuth(t)

	// Empty and non-conflicting rebase outcomes yield empty output.
	for _, tc := range []struct {
		name     string
		outcomes []api.OverlayRebaseOutcome
	}{
		{"nil_outcomes", nil},
		{"merged_no_conflicts", []api.OverlayRebaseOutcome{{OverlayID: "ov-1", Status: api.WorkerMergeStatusMerged}}},
		{"rebasing_without_conflicts", []api.OverlayRebaseOutcome{{OverlayID: "ov-2", Status: api.WorkerMergeStatusRebasing}}},
	} {
		out, err := guidance.RenderOverlayRebaseConflictBanners(t.Context(), auth.Reach, "parent-ov", tc.outcomes)
		contractcheck.FailErr(t, "RenderOverlayRebaseConflictBanners "+tc.name, err)
		if out != "" {
			t.Errorf("%s: got %q, want empty", tc.name, out)
		}
	}

	// Conflicting children produce OVERLAY_REBASE_CONFLICT banners referencing each child and conflict path.
	conflictOut, err := guidance.RenderOverlayRebaseConflictBanners(t.Context(), auth.Reach, "parent-ov-9", []api.OverlayRebaseOutcome{
		{OverlayID: "child-ok", Status: api.WorkerMergeStatusMerged},
		{OverlayID: "child-a", Status: api.WorkerMergeStatusRebasing, Conflicts: []string{"internal/a.go", "internal/b.go"}},
		{OverlayID: "child-b", Status: api.WorkerMergeStatusRebasing, Conflicts: []string{"cmd/main.go"}},
	})
	contractcheck.FailErr(t, "RenderOverlayRebaseConflictBanners conflicts", err)
	for _, want := range []string{"OVERLAY_REBASE_CONFLICT", "child-a", "child-b", "parent-ov-9", "internal/a.go", "cmd/main.go"} {
		if !strings.Contains(conflictOut, want) {
			t.Errorf("rebase conflict banner missing %q:\n%s", want, conflictOut)
		}
	}
	if strings.Contains(conflictOut, "child-ok") {
		t.Errorf("rebase conflict banner should skip non-conflicting child-ok:\n%s", conflictOut)
	}

	// RenderOverlayParentRejectedBanners: empty vs orphaned children.
	emptyRej, err := guidance.RenderOverlayParentRejectedBanners(t.Context(), "parent-ov-9", nil)
	contractcheck.FailErr(t, "RenderOverlayParentRejectedBanners empty", err)
	if emptyRej != "" {
		t.Errorf("empty orphaned list produced %q, want empty", emptyRej)
	}
	rejOut, err := guidance.RenderOverlayParentRejectedBanners(t.Context(), "parent-ov-9", []string{"orphan-1", "orphan-2"})
	contractcheck.FailErr(t, "RenderOverlayParentRejectedBanners orphans", err)
	for _, want := range []string{"OVERLAY_PARENT_REJECTED", "orphan-1", "orphan-2", "parent-ov-9"} {
		if !strings.Contains(rejOut, want) {
			t.Errorf("parent-rejected banner missing %q:\n%s", want, rejOut)
		}
	}
}

// GAP-27: guidance.RenderCommandOutputOmitted, RenderTodayLine, FormatSecretReceiptMarker, FormatPeriodHintMarker.
func TestGuidanceCatalogAndHostMarkersCartesianWitness(t *testing.T) {
	t.Parallel()
	auth := stockAgentCoordinatorAuth(t)

	omittedByComplete := map[bool]string{}
	for _, complete := range []bool{false, true} {
		out, err := guidance.RenderCommandOutputOmitted(t.Context(), auth.Reach, "120", "48 KB", ".paintedwolf/out/cmd-1.log", 81, 200, 200, 64000, complete)
		contractcheck.FailErr(t, "RenderCommandOutputOmitted", err)
		if strings.TrimSpace(out) == "" || !strings.Contains(out, ".paintedwolf/out/cmd-1.log") {
			t.Errorf("RenderCommandOutputOmitted(complete=%t) missing path or empty:\n%s", complete, out)
		}
		omittedByComplete[complete] = out
	}
	if omittedByComplete[false] == omittedByComplete[true] {
		t.Errorf("RenderCommandOutputOmitted produced identical output for complete=false and complete=true:\n%s", omittedByComplete[false])
	}

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		cutoff string
		wants  []string
	}{
		{"without_cutoff", "", []string{"Saturday", "2026-12-05"}},
		{"with_cutoff", "2026-06", []string{"Saturday", "2026-12-05", "2026-06"}},
	} {
		out, err := guidance.RenderTodayLine(t.Context(), now, tc.cutoff)
		contractcheck.FailErr(t, "RenderTodayLine "+tc.name, err)
		for _, want := range tc.wants {
			if !strings.Contains(out, want) {
				t.Errorf("RenderTodayLine(%s) missing %q: %q", tc.name, want, out)
			}
		}
	}

	// Host markers round-trip and negative parse.
	secLine := guidance.FormatSecretReceiptMarker("tok-alpha", 3)
	tok, cnt, ok := guidance.ParseSecretReceiptMarker(secLine)
	if !ok || tok != "tok-alpha" || cnt != 3 {
		t.Errorf("ParseSecretReceiptMarker(%q) = (%q, %d, %t), want (tok-alpha, 3, true)", secLine, tok, cnt, ok)
	}
	if _, _, ok := guidance.ParseSecretReceiptMarker("plain non-marker line"); ok {
		t.Errorf("ParseSecretReceiptMarker accepted non-marker line")
	}

	periodLine := guidance.FormatPeriodHintMarker("2024")
	year, ok := guidance.ParsePeriodHintMarker(periodLine)
	if !ok || year != "2024" {
		t.Errorf("ParsePeriodHintMarker(%q) = (%q, %t), want (2024, true)", periodLine, year, ok)
	}
	if _, ok := guidance.ParsePeriodHintMarker("plain non-marker line"); ok {
		t.Errorf("ParsePeriodHintMarker accepted non-marker line")
	}
}

// GAP-28: turnnudges.Service.SpendRunway and SpendSoftStop positive and non-trigger negative cases.
func TestSpendNudgesCartesianWitness(t *testing.T) {
	t.Parallel()
	s, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock", err)
	auth := stockAgentCoordinatorAuth(t)

	coordSess := &api.Session{ID: "coord-spend"}
	workerSess := &api.Session{ID: "worker-spend", ParentSessionID: "coord-spend"}

	// SpendRunway: positive when ClaimWarning returns true; empty when false/nil.
	svcClaim := turnnudges.New(nil, staticSpendClaim(true))
	svcClaim.SetPrompts(s.Engine())
	runway := svcClaim.SpendRunway(t.Context(), coordSess, auth.Reader, 25.0)
	if runway.Empty() || runway.SignalID != string(anchor.TurnSpendRunwayLow) {
		t.Fatalf("SpendRunway positive = %+v, want non-empty SignalID=%q", runway, anchor.TurnSpendRunwayLow)
	}

	svcNoClaim := turnnudges.New(nil, staticSpendClaim(false))
	svcNoClaim.SetPrompts(s.Engine())
	if got := svcNoClaim.SpendRunway(t.Context(), coordSess, auth.Reader, 25.0); !got.Empty() {
		t.Errorf("SpendRunway(ClaimWarning=false) = %+v, want empty", got)
	}
	if got := svcClaim.SpendRunway(t.Context(), nil, auth.Reader, 25.0); !got.Empty() {
		t.Errorf("SpendRunway(nil session) = %+v, want empty", got)
	}

	// SpendSoftStop: positive on coordinator with valid Reader; empty on worker, nil session, nil service.
	soft := svcClaim.SpendSoftStop(t.Context(), coordSess, auth.Reader)
	if soft.Empty() || soft.SignalID != string(anchor.TurnSpendSoftStop) {
		t.Fatalf("SpendSoftStop positive = %+v, want non-empty SignalID=%q", soft, anchor.TurnSpendSoftStop)
	}
	if got := svcClaim.SpendSoftStop(t.Context(), workerSess, auth.Reader); !got.Empty() {
		t.Errorf("SpendSoftStop(worker) = %+v, want empty", got)
	}
	if got := svcClaim.SpendSoftStop(t.Context(), nil, auth.Reader); !got.Empty() {
		t.Errorf("SpendSoftStop(nil session) = %+v, want empty", got)
	}
	var nilSvc *turnnudges.Service
	if got := nilSvc.SpendSoftStop(t.Context(), coordSess, auth.Reader); !got.Empty() {
		t.Errorf("SpendSoftStop(nil service) = %+v, want empty", got)
	}
}

// GAP-29: compaction.RenderContinuation across levels, with and without
// readable records, and toolfeedback.ProgramPolicyBlock.RenderSettled.
func TestContinuationAndSettledPolicyBlockCartesianWitness(t *testing.T) {
	t.Parallel()

	exitZero := 0
	baseSources := []messageview.ContinuationSource{
		{
			Ord: 1, MessageID: "msg-1", Tool: "read", Handles: []string{"read#1"},
			Conclusion: "Confirmed schema contract",
		},
		{
			Ord: 2, MessageID: "msg-2", Tool: "command", Handles: []string{"cmd#2"},
			Command: "go test ./...",
			Execution: &messageview.ContinuationExecution{
				SourceVerdict: "passed", ProgramState: "completed", ExitCode: &exitZero,
			},
		},
	}

	for _, records := range []bool{false, true} {
		ctx := t.Context()
		if records {
			ctx = toolreach.WithRequest(ctx, promptstest.RecordsReach(t, recordrelations.Reach{}, "command"))
		}
		for _, tc := range []struct {
			name        string
			window      int
			tokens      int
			wantLevels  []string
			wantContain string
		}{
			{"detailed_budget", 65536, 4096, []string{"detailed"}, "Confirmed schema contract"},
			{"compact_window", 8192, 512, []string{"compact", "references"}, "cmd#2"},
			{"references_tight", 65536, 64, []string{"references"}, ""},
		} {
			rec := &messageview.Continuation{
				ThroughOrd: 2,
				Window:     tc.window,
				Summary: messageview.ContinuationSummary{
					Facts: []messageview.ContinuationSummaryItem{
						{Text: "fact-1", StartOrd: 1, EndOrd: 2},
						{Text: "fact-2", StartOrd: 1, EndOrd: 2},
						{Text: "fact-3", StartOrd: 1, EndOrd: 2},
					},
					Completed: []messageview.ContinuationSummaryItem{{Text: "verified", StartOrd: 1, EndOrd: 2}},
				},
				Sources:     baseSources,
				RemovedRows: len(baseSources),
			}
			out, err := compaction.RenderContinuation(ctx, rec, tc.tokens)
			contractcheck.FailErr(t, "RenderContinuation "+tc.name, err)
			if strings.TrimSpace(out) == "" {
				t.Errorf("%s (records=%t): rendered empty continuation", tc.name, records)
			}
			if !slices.Contains(tc.wantLevels, rec.Level) {
				t.Errorf("%s (records=%t): level=%q, want one of %v", tc.name, records, rec.Level, tc.wantLevels)
			}
			if tc.wantContain != "" && !strings.Contains(out, tc.wantContain) {
				t.Errorf("%s (records=%t): missing %q:\n%s", tc.name, records, tc.wantContain, out)
			}
		}
	}

	// toolfeedback.ProgramPolicyBlock.RenderSettled via real oar.GuardPipeline + BlockPlane.EvaluateProgram.
	ruleDir := t.TempDir()
	ruleYAML := `spec_version: '1.0'
id: APPROVAL_RULE_DENIED
kind: policy
on: tool.pre_invoke
selector: {}
when: "true"
effect: block
what: "Blocked by Cartesian settled policy witness."
why: "Verifies RenderSettled delivers frozen policy copy."
fix: "Use the permitted route."
`
	contractcheck.FailErr(t, "write settled policy rule", os.WriteFile(filepath.Join(ruleDir, "settled.yaml"), []byte(ruleYAML), 0o600))
	loader, err := oar.NewLoader("")
	contractcheck.FailErr(t, "oar.NewLoader", err)
	rules, err := loader.LoadDir(extpacks.OnDisk(ruleDir))
	contractcheck.FailErr(t, "loader.LoadDir", err)
	pipeline := oar.NewGuardPipeline(rules, loader, nil)
	pipeline.EnableAnchor(oar.AnchorToolPreInvoke)
	renderer := oar.NewRenderer(guidance.NewStaticRejectFormatter(&guidance.HintConfig{}), nil)
	bp := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: renderer}

	evalErr := bp.EvaluateProgram(t.Context(), oar.AnchorToolPreInvoke, "command", "coordinator", map[string]any{"command": "echo hi"}, nil, func(context.Context, int64) error { return nil })
	var block *toolfeedback.ProgramPolicyBlock
	if !errors.As(evalErr, &block) || block == nil {
		t.Fatalf("EvaluateProgram returned %v, want *toolfeedback.ProgramPolicyBlock", evalErr)
	}
	if !block.MatchesProgress() {
		t.Errorf("MatchesProgress() = false for nil-operation block, want true")
	}

	settledErr := block.RenderSettled(t.Context(), renderer, &toolrejection.ToolReject{
		Code: policycode.ApprovalRuleDenied,
		Data: map[string]any{"detail": "admitted"},
	})
	var refusal *guidance.Refusal
	if !errors.As(settledErr, &refusal) || refusal == nil {
		t.Fatalf("RenderSettled returned %T (%v), want *guidance.Refusal", settledErr, settledErr)
	}
	if refusal.Code() != policycode.ApprovalRuleDenied || !strings.Contains(refusal.Error(), "Blocked by Cartesian settled policy witness.") {
		t.Errorf("RenderSettled refusal = code=%q text=%q", refusal.Code(), refusal.Error())
	}

	// Negative fail-closed cases: mismatched code, nil reject, nil block.
	if err := block.RenderSettled(t.Context(), renderer, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid}); err == nil {
		t.Errorf("RenderSettled(mismatched code) succeeded, want error")
	}
	if err := block.RenderSettled(t.Context(), renderer, nil); err == nil {
		t.Errorf("RenderSettled(nil reject) succeeded, want error")
	}
	var nilBlock *toolfeedback.ProgramPolicyBlock
	if err := nilBlock.RenderSettled(t.Context(), renderer, &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied}); err == nil {
		t.Errorf("RenderSettled(nil block) succeeded, want error")
	}
}
