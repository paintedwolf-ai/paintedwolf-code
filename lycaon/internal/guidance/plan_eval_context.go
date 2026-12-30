package guidance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
)

// PlanProgress is a host-computed snapshot of plan workflow state at tool-eval time.
type PlanProgress struct {
	PhaseInferred     int      `json:"phase_inferred"`
	PhaseInferredName string   `json:"phase_inferred_name"`
	ProgressChecklist string   `json:"progress_checklist"`
	ChecklistHash     string   `json:"checklist_hash"`
	NextAction        string   `json:"next_action"`
	PlanPath          string   `json:"plan_path,omitempty"`
	ResearchDepth     string   `json:"research_depth,omitempty"`
	ReviewDepth       string   `json:"review_depth,omitempty"`
	ScopeDisplay      string   `json:"scope_display,omitempty"`
	BreakingDisplay   string   `json:"breaking_display,omitempty"`
	SkippedPhases     []string `json:"skipped_phases,omitempty"`
}

// DispatchSnapshot carries session/workflow counters for plan phase inference.
type DispatchSnapshot struct {
	ResearchDispatches int
	CriticDispatches   int
}

// DispatchFromVars extracts research/critic dispatch counts when present in vars.
func DispatchFromVars(vars map[string]any) DispatchSnapshot {
	if vars == nil {
		return DispatchSnapshot{}
	}
	return DispatchSnapshot{
		ResearchDispatches: intVar(vars, "research_dispatch_count", "research.dispatches"),
		CriticDispatches:   intVar(vars, "critic_dispatch_count", "critic.dispatches"),
	}
}

// ComputePlanProgress infers the active milestone and checklist from plan
// markdown. A workflow that declares no milestones has no plan progress.
func ComputePlanProgress(ctx context.Context, milestones PlanMilestones, markdown string, skipped SkippedPhases, snap DispatchSnapshot) (PlanProgress, error) {
	if len(milestones) == 0 {
		return PlanProgress{}, nil
	}
	text := strings.TrimSpace(markdown)
	phase, items, err := inferPlanPhase(milestones, text, skipped, snap)
	if err != nil {
		return PlanProgress{}, err
	}
	next, err := milestones.nextAction(ctx, phase, skipped)
	if err != nil {
		return PlanProgress{}, err
	}
	checklist := formatChecklist(items)
	sum := sha256.Sum256([]byte(checklist))
	return PlanProgress{
		PhaseInferred:     phase,
		PhaseInferredName: milestones[phase].Label,
		ProgressChecklist: checklist,
		ChecklistHash:     hex.EncodeToString(sum[:]),
		NextAction:        next,
		ResearchDepth:     declaredResearchDepth(text),
		ReviewDepth:       reviewDepthSection(text),
		ScopeDisplay:      sectionSnippet(text, "## Scope", "## Plan implementation scope"),
		BreakingDisplay:   sectionSnippet(text, "## Breaking changes", "## Breaking", "## Plan breaking changes"),
		SkippedPhases:     milestones.skippedIDs(skipped),
	}, nil
}

type checkItem struct {
	label string
	done  bool
}

// inferPlanPhase returns the first incomplete milestone, or the last when all
// complete. Milestones before it are checked off, and a set skip marker checks
// off the milestones that name it.
func inferPlanPhase(milestones PlanMilestones, text string, skipped SkippedPhases, snap DispatchSnapshot) (int, []checkItem, error) {
	items := make([]checkItem, len(milestones))
	reached := len(milestones)
	for i, m := range milestones {
		complete, ok := planMilestoneComplete[m.ID]
		if !ok {
			return 0, nil, fmt.Errorf("plan milestone %q has no host completion predicate", m.ID)
		}
		isSkipped := skipped.has(m.SkippedBy)
		items[i] = checkItem{label: m.Label, done: isSkipped}
		in := planMilestoneInput{text: text, snap: snap}
		if reached == len(milestones) && !isSkipped && !complete(in) {
			reached = i
		}
	}
	for i := range reached {
		items[i].done = true
	}
	return min(reached, len(milestones)-1), items, nil
}

func formatChecklist(items []checkItem) string {
	var b strings.Builder
	for i, it := range items {
		mark := "[ ]"
		if it.done {
			mark = "[x]"
		}
		fmt.Fprintf(&b, "%s Phase %d — %s\n", mark, i, it.label)
	}
	return strings.TrimRight(b.String(), "\n")
}

func scopeOrBreakingMissing(text string) bool {
	return conditions.PlanSectionMissing(text, "## Scope", "## Plan implementation scope") ||
		conditions.PlanSectionMissing(text, "## Breaking changes", "## Breaking", "## Plan breaking changes")
}

// declaredResearchDepth returns the vocabulary member the blueprint declares, or
// "" when it declares none. Display only, read from the field the gate reads.
func declaredResearchDepth(text string) string {
	declared, ok := conditions.PlanFieldDeclared(text, conditions.ResearchDepthFieldKey)
	if !ok {
		return ""
	}
	return declared.ID
}

func reviewDepthSection(text string) string {
	return sectionSnippet(text, "## Plan review depth")
}

func sectionSnippet(text string, headings ...string) string {
	for _, h := range headings {
		if body := conditions.PlanSectionContent(text, h); body != "" {
			return body
		}
	}
	return ""
}

func (d PlanMilestones) skippedIDs(skipped SkippedPhases) []string {
	var out []string
	for i, m := range d {
		if skipped.has(m.SkippedBy) {
			out = append(out, strconv.Itoa(i))
		}
	}
	return out
}

func (d PlanMilestones) nextAction(ctx context.Context, phase int, skipped SkippedPhases) (string, error) {
	m := d[phase]
	text := m.Next
	if m.SkippedNext != "" && skipped.has(m.SkippedBy) {
		text = m.SkippedNext
	}
	next, err := renderPlanCopy(ctx, text)
	if err != nil {
		return "", fmt.Errorf("plan milestone %q: %w", m.ID, err)
	}
	return next, nil
}

func intVar(vars map[string]any, keys ...string) int {
	for _, key := range keys {
		if v, ok := vars[key]; ok {
			switch n := v.(type) {
			case int:
				return n
			case int64:
				return int(n)
			case float64:
				return int(n)
			}
		}
	}
	return 0
}
