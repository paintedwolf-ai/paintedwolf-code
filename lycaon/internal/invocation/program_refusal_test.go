package invocation

import (
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestActivityRefusalRequiresNoWork(t *testing.T) {
	refused := activityCounts{total: 1, refused: 1}
	done := activityCounts{total: 1}
	for _, tc := range []struct {
		name   string
		counts []activityCounts
		want   api.CommandActivityState
	}{
		{"all refused", []activityCounts{refused, refused}, api.CommandActivityStateRefused},
		{"stopped after success", []activityCounts{done, refused}, api.CommandActivityStateFailed},
		{"success after refusal", []activityCounts{refused, done}, api.CommandActivityStateFailed},
		{"saved", []activityCounts{refused, {total: 1, refused: 1, effects: 1}}, api.CommandActivityStateFailed},
		{"uncertain", []activityCounts{refused, {total: 1, refused: 1, uncertain: 1}}, api.CommandActivityStateFailed},
		{"all completed", []activityCounts{done, done}, api.CommandActivityStateCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var combined activityCounts
			var inputs []activityInput
			for i, c := range tc.counts {
				combined.total += c.total
				combined.refused += c.refused
				combined.effects += c.effects
				combined.uncertain += c.uncertain
				id := strconv.Itoa(i)
				inputs = append(inputs, withReads(activityFixture(id, "root", "sed", "sed", i*4), id+".txt"))
			}
			for _, counts := range [][]activityCounts{tc.counts, {combined}} {
				groups := activityGroups(inputs[:len(counts)]...)
				for i, c := range counts {
					groups[i].counts = c
				}
				rows := composeActivityGroups(groups, activityProgramSettled)
				if len(rows) != 1 || rows[0].State != tc.want || len(rows[0].Steps) != len(groups) ||
					rows[0].CompletedEffects != combined.effects || rows[0].UncertainEffects != combined.uncertain {
					t.Errorf("runs %+v: got %+v, want one %s row", counts, rows, tc.want)
				}
			}
		})
	}
}
