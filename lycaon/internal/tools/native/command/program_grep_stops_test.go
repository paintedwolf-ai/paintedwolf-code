package command

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestStateGrepStopsSummarizesEverySearch(t *testing.T) {
	e := &programEvaluation{run: &programRun{}}
	e.callTC.Effects.Out = &tools.ToolInvocationOut{}
	stops := &tools.GrepStops{}
	e.run.tc.Effects.GrepStops = stops
	stateGrepStops(e)
	if e.callTC.Effects.Out.Facts.HasCode(policycode.GrepStoppedFiles) {
		t.Fatal("a program with no stops carried the feedback")
	}
	stops.Add(tools.GrepSearch{SearchedFiles: 3})
	stops.Add(tools.GrepSearch{Stopped: []tools.GrepStoppedFile{{Path: "a", Line: 4, RecordBytes: 9, Resource: "evaluation_memory_bytes", Memory: true, LinesEmitted: 2}}, SearchedFiles: 3, MatchedFiles: 1, PatternLiteral: true})
	stops.Add(tools.GrepSearch{Stopped: []tools.GrepStoppedFile{{Path: "b", Line: 1, Resource: "regex_work_steps"}}, SearchedFiles: 2, MatchedFiles: 2})
	stateGrepStops(e)
	details := e.callTC.Effects.Out.Facts.FeedbackFor(policycode.GrepStoppedFiles).Details
	inputs, _ := details["grep_stopped_inputs"].([]string)
	if details["grep_input_path"] != "a" || details["grep_stop_line"] != 4 || details["grep_record_bytes"] != int64(9) ||
		details["grep_stop_memory"] != true || details["grep_lines_emitted_before_stop"] != 2 || details["grep_pattern_literal"] != true ||
		details["grep_stopped_count"] != 2 || details["grep_searched_files"] != 5 || details["grep_matched_files"] != 3 ||
		!slices.Equal(inputs, []string{"a:4", "b:1"}) {
		t.Fatalf("details = %+v", details)
	}
}

// Over stop totals around the producer list cap, split across one to three
// searches, the stated count is exact, the list keeps the first stops in order
// up to the cap, and the list is marked incomplete exactly when stops were left
// out.
func TestStateGrepStopsBoundsListAtCapWithExactTotal(t *testing.T) {
	limit := guidance.MaxAdvisoryProducerListItems
	for _, total := range []int{1, 2, limit - 1, limit, limit + 1, 2*limit + 3} {
		for searchCount := 1; searchCount <= 3; searchCount++ {
			if searchCount > total {
				continue
			}
			e := &programEvaluation{run: &programRun{}}
			e.callTC.Effects.Out = &tools.ToolInvocationOut{}
			stops := &tools.GrepStops{}
			e.run.tc.Effects.GrepStops = stops
			var want []string
			line := 0
			for s := range searchCount {
				n := total / searchCount
				if s == searchCount-1 {
					n = total - line
				}
				stopped := make([]tools.GrepStoppedFile, n)
				for i := range stopped {
					line++
					stopped[i] = tools.GrepStoppedFile{Path: fmt.Sprintf("dir%d/file.txt", s), Line: line, Resource: "regex_work_steps"}
					want = append(want, fmt.Sprintf("dir%d/file.txt:%d", s, line))
				}
				stops.Add(tools.GrepSearch{Stopped: stopped, SearchedFiles: n + 1, MatchedFiles: 1})
			}
			stateGrepStops(e)
			details := e.callTC.Effects.Out.Facts.FeedbackFor(policycode.GrepStoppedFiles).Details
			inputs, _ := details["grep_stopped_inputs"].([]string)
			label := fmt.Sprintf("total %d over %d searches", total, searchCount)
			if details["grep_stopped_count"] != total || !slices.Equal(inputs, want[:min(total, limit)]) {
				t.Fatalf("%s: count %v, %d inputs", label, details["grep_stopped_count"], len(inputs))
			}
			if stated := guidance.StatedList(details); stated.Total != total || stated.Complete != (total <= limit) || !slices.Equal(stated.Items, inputs) {
				t.Fatalf("%s: stated total %d, complete %t, %d items", label, stated.Total, stated.Complete, len(stated.Items))
			}
		}
	}
}

func TestStateDatabaseLimitsCarriesTheProgramCount(t *testing.T) {
	e := &programEvaluation{run: &programRun{}}
	e.callTC.Effects.Out = &tools.ToolInvocationOut{}
	limited := &workspace.StatementLimits{}
	e.run.tc.Effects.DatabaseLimits = limited
	stateDatabaseLimits(e)
	if e.callTC.Effects.Out.Facts.HasCode(policycode.CommandDatabaseLimitedFiles) {
		t.Fatal("a program that left no files out carried the feedback")
	}
	limited.Add(3, false)
	limited.Add(0, false)
	limited.Add(2, false)
	stateDatabaseLimits(e)
	details := e.callTC.Effects.Out.Facts.FeedbackFor(policycode.CommandDatabaseLimitedFiles).Details
	if details["database_limited_files"] != int64(5) || details["database_limited_prefix"] != true {
		t.Fatalf("scoped details = %+v", details)
	}

	mixed := &programEvaluation{run: &programRun{}}
	mixed.callTC.Effects.Out = &tools.ToolInvocationOut{}
	mixedLimits := &workspace.StatementLimits{}
	mixed.run.tc.Effects.DatabaseLimits = mixedLimits
	mixedLimits.Add(3, false)
	mixedLimits.Add(2, true)
	mixedLimits.Add(0, false)
	mixedLimits.Add(4, false)
	stateDatabaseLimits(mixed)
	mixedDetails := mixed.callTC.Effects.Out.Facts.FeedbackFor(policycode.CommandDatabaseLimitedFiles).Details
	if mixedDetails["database_limited_files"] != int64(9) || mixedDetails["database_limited_prefix"] != false {
		t.Fatalf("mixed details = %+v", mixedDetails)
	}
}
