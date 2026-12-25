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
		code            policycode.Code
		want, unrelated string
	}{
		{policycode.WorkerSummaryNoArtifact, recovery, handle},
		{policycode.WorkerEvidenceHandleUnknown, handle, recovery},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			result := workercompletion.WorkerSummaryEvalResult{HintCode: tc.code, HintData: data}
			text, err := result.FormatFeedback(t.Context(), hints)
			testutil.FailErr(t, "format registry feedback", err)
			if !strings.Contains(text, tc.want) || strings.Contains(text, tc.unrelated) || !strings.Contains(text, tc.code.String()) {
				t.Fatalf("feedback for %s must identify the code and select %q without %q, got %q", tc.code, tc.want, tc.unrelated, text)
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
