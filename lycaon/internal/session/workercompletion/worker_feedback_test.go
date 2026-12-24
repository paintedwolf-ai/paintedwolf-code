package workercompletion_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerSummaryFeedbackSelectsFactsByHint(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	const handle, recovery = "read#931", "inspect-change-742"
	data := map[string]any{
		"offenders_sample":  handle,
		"offender_count":    1,
		"offenders_omitted": 0,
		"next_steps":        recovery,
	}
	for _, tc := range []struct {
		code      policycode.Code
		want      []string
		unrelated []string
	}{
		{policycode.WorkerSummaryNoArtifact, []string{recovery}, []string{handle}},
		{policycode.WorkerEvidenceHandleUnknown, []string{handle, recovery}, nil},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			result := workercompletion.WorkerSummaryEvalResult{HintCode: tc.code, HintData: data}
			text, err := result.FormatFeedback(t.Context(), hints)
			testutil.FailErr(t, "format registry feedback", err)
			for _, want := range append(tc.want, tc.code.String()) {
				if !strings.Contains(text, want) {
					t.Errorf("feedback for %s lacks %q: %q", tc.code, want, text)
				}
			}
			for _, unrelated := range tc.unrelated {
				if strings.Contains(text, unrelated) {
					t.Errorf("feedback for %s carries another rule's fact %q: %q", tc.code, unrelated, text)
				}
			}
		})
	}
}

// [OAR-COPY-1] Completion feedback retains the evaluated branch and literal values.
func TestWorkerSummaryFeedbackPreservesFrozenCopy(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	for _, effect := range []oarcore.Effect{oarcore.EffectBlock, oarcore.EffectNudge} {
		result := workercompletion.WorkerSummaryEvalResult{HintCode: policycode.WorkerSummaryNoArtifact, HintEffect: effect, HintData: map[string]any{"count": 99}, HintCopy: map[string]string{"what": "Measured 3 changes", "fix": "Retain {{ count }} literally"}}
		text, err := result.FormatFeedback(t.Context(), nil)
		testutil.FailErr(t, "format frozen completion feedback", err)
		if !strings.Contains(text, "Measured 3 changes") || !strings.Contains(text, "{{ count }}") {
			t.Fatalf("copy was replaced or evaluated again: %s", text)
		}
		frozen := result.PolicyFeedback()
		result.HintCopy["what"] = "changed"
		result.HintData["count"] = 0
		if frozen == nil || frozen.Code != result.HintCode.String() || frozen.Effect != string(effect) ||
			frozen.Copy["what"] != "Measured 3 changes" || frozen.Details["count"] != 99 {
			t.Fatalf("feedback lost its evaluated decision or data: %+v", frozen)
		}
	}
}
