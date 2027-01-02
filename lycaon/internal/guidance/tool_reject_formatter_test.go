package guidance

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestToolRejectFormatter_CompactRejectShape(t *testing.T) {
	setTestRenderer(t)
	dedup := NewFeedbackDeduper()
	f := NewToolRejectFormatter(dedup)
	out := denyOutcome{
		rejectCode: "SPEC_POSTURE_STUB_REQUIRED",
		phase:      "1",
		phaseName:  "Research depth (stub plan file)",
		min:        "Write a plan stub",
	}
	block, err := f.FormatBlock(t.Context(), "s1", "task", out, PlanProgress{
		ProgressChecklist: "[ ] Phase 1 — Research depth (stub plan file)\n",
		ChecklistHash:     "h1",
	}, phaseFixtureCopy())
	testutil.FailErr(t, "f.FormatBlock failed", err)
	for _, want := range []string{">>> Spec posture blocked", "Blocked at: Phase 1 — Research depth (stub plan file)", "Cause:", "Fix:", "Progress:", "Code: SPEC_POSTURE_STUB_REQUIRED"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
	if !strings.Contains(block, "Details:") {
		t.Fatalf("expected Details on first block, got:\n%s", block)
	}
}

func TestFeedbackDedup_SecondRejectOmitsDetails(t *testing.T) {
	setTestRenderer(t)
	dedup := NewFeedbackDeduper()
	f := NewToolRejectFormatter(dedup)
	out := denyOutcome{
		rejectCode: "SPEC_POSTURE_STUB_REQUIRED",
		phase:      "1",
		phaseName:  "Research depth (stub plan file)",
		min:        "Write a plan stub",
	}
	progress := PlanProgress{
		ProgressChecklist: "[ ] Phase 1 — Research depth (stub plan file)\n",
		ChecklistHash:     "h1",
	}
	first, err := f.FormatBlock(t.Context(), "s1", "task", out, progress, phaseFixtureCopy())
	testutil.FailErr(t, "f.FormatBlock failed", err)
	second, err := f.FormatBlock(t.Context(), "s1", "task", out, progress, phaseFixtureCopy())
	testutil.FailErr(t, "f.FormatBlock failed", err)
	if !strings.Contains(first, "Details:") {
		t.Fatalf("expected first includes Details")
	}
	if strings.Contains(second, "Details:") {
		t.Fatalf("expected second omits Details, got:\n%s", second)
	}
}

func TestFeedbackDedup_VerboseAlwaysDetails(t *testing.T) {
	t.Setenv("LYCAON_TOOL_FEEDBACK_VERBOSE", "1")
	setTestRenderer(t)
	dedup := NewFeedbackDeduper()
	f := NewToolRejectFormatter(dedup)
	out := denyOutcome{
		rejectCode: "SPEC_POSTURE_STUB_REQUIRED",
		phase:      "1",
		phaseName:  "Research depth (stub plan file)",
		min:        "Write a plan stub",
	}
	progress := PlanProgress{
		ProgressChecklist: "[ ] Phase 1 — Research depth (stub plan file)\n",
		ChecklistHash:     "h1",
	}
	a, _ := f.FormatBlock(t.Context(), "s1", "task", out, progress, phaseFixtureCopy())
	b, _ := f.FormatBlock(t.Context(), "s1", "task", out, progress, phaseFixtureCopy())
	if !strings.Contains(a, "Details:") || !strings.Contains(b, "Details:") {
		t.Fatalf("expected verbose always includes Details")
	}
}

type denyOutcome struct {
	rejectCode string
	phase      string
	phaseName  string
	min        string
	max        string
}

func (o denyOutcome) GetRejectCode() string        { return o.rejectCode }
func (o denyOutcome) GetPhaseRequired() string     { return o.phase }
func (o denyOutcome) GetPhaseRequiredName() string { return o.phaseName }
func (o denyOutcome) GetMinRequired() string       { return o.min }
func (o denyOutcome) GetMaxPlaybook() string       { return o.max }

func TestToolRejectFormatterRetainsFrozenRecovery(t *testing.T) {
	setTestRenderer(t)
	f := NewToolRejectFormatter(NewFeedbackDeduper())
	out := denyOutcome{rejectCode: "SPEC_POSTURE_SCOPE_REQUIRED", phase: "0", phaseName: "Infer"}
	block, err := f.FormatBlock(t.Context(), "s1", "task", out, PlanProgress{NextAction: "add scope"}, phaseFixtureCopy())
	testutil.FailErr(t, "f.FormatBlock failed", err)
	if !strings.Contains(block, "Fix: recover {{ literal.path }}") {
		t.Fatalf("expected hint fix in:\n%s", block)
	}
}

func TestToolRejectFormatter_ProgressCompactFromChecklist(t *testing.T) {
	setTestRenderer(t)
	checklist := "[x] Phase 0 — Infer (completed-zero)\n[ ] Phase 1 — Research depth (unique-one)\n[ ] Phase 2 — Expand plan (unique-two)\n"
	for _, tc := range []struct {
		name      string
		phase     string
		phaseName string
		wantLine  string
		notWant   string
	}{
		{name: "phase_1", phase: "1", phaseName: "Research depth", wantLine: "unique-one", notWant: "completed-zero"},
		{name: "phase_2", phase: "2", phaseName: "Expand plan", wantLine: "unique-two", notWant: "completed-zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewToolRejectFormatter(NewFeedbackDeduper())
			out := denyOutcome{
				rejectCode: "SPEC_POSTURE_DELEGATION_FORBIDDEN",
				phase:      tc.phase,
				phaseName:  tc.phaseName,
			}
			progress := PlanProgress{
				ProgressChecklist: checklist,
				ChecklistHash:     "h2",
			}
			first, err := f.FormatBlock(t.Context(), "s1", "plan_from_blueprint", out, progress, phaseFixtureCopy())
			testutil.FailErr(t, "first FormatBlock failed", err)
			if !strings.Contains(first, "Progress:") || !strings.Contains(first, tc.wantLine) {
				t.Fatalf("first block missing %q:\n%s", tc.wantLine, first)
			}
			// Repeat call emits compact progress without details, isolating the selected checklist line.
			repeat, err := f.FormatBlock(t.Context(), "s1", "plan_from_blueprint", out, progress, phaseFixtureCopy())
			testutil.FailErr(t, "repeat FormatBlock failed", err)
			if !strings.Contains(repeat, "Progress:") || !strings.Contains(repeat, tc.wantLine) {
				t.Fatalf("repeat compact block missing selected phase line %q:\n%s", tc.wantLine, repeat)
			}
			if strings.Contains(repeat, tc.notWant) {
				t.Fatalf("repeat compact block selected wrong phase %q:\n%s", tc.notWant, repeat)
			}
		})
	}
}

func TestNewToolRejectFormatter_NilDedupUsesDefault(t *testing.T) {
	f := NewToolRejectFormatter(nil)
	if f == nil || f.dedup == nil {
		t.Fatal("expected default deduper")
	}
}

func phaseFixtureCopy() map[string]string {
	return map[string]string{"what": "observed refusal", "cause": "structured cause", "why": "preserve the boundary", "fix": "recover {{ literal.path }}", "instead": "use {% literal.branch %}"}
}

func TestPhaseFeedbackPreservesEveryCopyField(t *testing.T) {
	setTestRenderer(t)
	copy := phaseFixtureCopy()
	out := denyOutcome{rejectCode: "FIXTURE", phase: "2", min: "branch-specific action"}
	block, err := NewToolRejectFormatter(nil).FormatBlock(t.Context(), "s1", "task", out, PlanProgress{}, copy)
	testutil.FailErr(t, "render phase feedback", err)
	for field, value := range copy {
		if !strings.Contains(block, value) {
			t.Fatalf("lost frozen %s: %s", field, block)
		}
	}
	if !strings.Contains(block, out.min) {
		t.Fatalf("lost host branch requirement: %s", block)
	}
}
