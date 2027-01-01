package promptrender

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// checkSteadyRequests holds what a provider's prompt cache needs. A job, watch,
// terminal or page that starts or ends takes no tool from the list
// and changes no schema, and adds none where its launcher is offered. A skill's
// row stands in history, so its text is the same on every step.
func checkSteadyRequests(ctx context.Context, s *Stock, states []hoststate.CoordinatorState, sum *CartesianSummary) error {
	type step struct {
		surface, mode string
		roots         int
	}
	live := []toolcontract.ResourcePresence{
		{CommandJobs: true}, {Terminals: true}, {Pages: true}, {Watches: true},
		{CommandJobs: true, Terminals: true, Pages: true, Watches: true},
	}
	injects := prompts.NewInjectRenderer(s.Engine())
	var placedRows []string
	seen := map[step]bool{}
	for _, st := range states {
		at := step{st.TurnProfile.SurfaceID, string(st.SessionMode), st.RootCount}
		if st.Excluded || st.PackOverlayID != "stock" || at.surface == "" || st.RootCount > 1 || seen[at] {
			continue
		}
		seen[at] = true
		idle, err := hoststate.FreezeTurnAuthority(ctx, st)
		if err != nil {
			return err
		}
		for _, resources := range live {
			label := fmt.Sprintf("steady tools surface=%s mode=%s roots=%d live=%+v", at.surface, at.mode, at.roots, resources)
			sum.markCase(label)
			now, err := hoststate.FreezeTurnAuthorityWithResources(ctx, st, resources)
			if err != nil {
				return err
			}
			for _, name := range idle.Offered {
				if !slices.Contains(now.Offered, name) || !reflect.DeepEqual(idle.Schemas[name], now.Schemas[name]) {
					sum.Violations = append(sum.Violations, label+": "+name+" left the list or changed its schema")
				}
			}
			for _, name := range now.Offered {
				if slices.Contains(idle.Offered, name) {
					continue
				}
				if launcher := slices.IndexFunc(idle.Offered, func(l string) bool { return toolcontract.StartsResourceOf(l, name) }); launcher >= 0 {
					sum.Violations = append(sum.Violations, label+": "+name+" joined although "+idle.Offered[launcher]+" was offered without it")
				}
			}
		}
		procedure, err := inject.RenderSkillProcedureBlock(ctx, injects, idle.Reader, "sess-steady", prompts.CoordinatorProfileID, turnload.SkillPreload{
			Name: "verify-a-change", Body: "Run the declared project check.", Resources: []string{"references/checks.md"},
		})
		if err != nil {
			return err
		}
		rows := []string{procedure}
		for _, above := range []bool{false, true} {
			pointer, err := inject.RenderSkillPointerBlock(ctx, injects, idle.Reader, "sess-steady", prompts.CoordinatorProfileID, turnload.SkillRank{Name: "verify-a-change"}, above)
			if err != nil {
				return err
			}
			rows = append(rows, pointer)
		}
		rows = append(rows, inject.RenderSourceChangesBlock(ctx, injects, idle.Reader, "sess-steady", inject.SourceChangeBrief{
			Truncated: true, Files: []inject.SourceChangeFile{{Path: "notes.txt", Actor: "user", Op: "write", At: "14:02 UTC", Effects: 1}},
		}))
		if placedRows == nil {
			placedRows = rows
		} else if !slices.Equal(placedRows, rows) {
			sum.Violations = append(sum.Violations, fmt.Sprintf("surface=%s mode=%s roots=%d: a row placed in history follows the step", at.surface, at.mode, at.roots))
		}
	}
	if len(seen) == 0 {
		sum.Violations = append(sum.Violations, "no stock step was checked for steady requests")
	}
	return nil
}
