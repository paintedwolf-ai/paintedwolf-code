package toolhost

import (
	"context"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A read of the records shows a command's end exactly when a row that says how
// the command ended reaches the model whole.
func TestARecordsReadShowsTheEndsItDelivers(t *testing.T) {
	exited, reason, early, late := int64(1), "stopped_by_user", "2026-05-01T12:00:00.000000000Z", "2026-05-01T12:05:00.000000000Z"
	row := func(id string, endedAt *string) recordrelations.ProcessDetailsRow {
		return recordrelations.ProcessDetailsRow{Id: id, Incarnation: "boot", Mode: "background", Command: "make", StartedAt: early, EndedAt: endedAt}
	}
	rows := []recordrelations.ProcessDetailsRow{row("cmd-early", &early), row("cmd-exited", &late), row("cmd-stopped", &late), row("cmd-running", nil)}
	rows[0].ExitCode, rows[1].ExitCode, rows[2].Reason = &exited, &exited, &reason
	f := wireRecordsSQLiteFixture(t, &recordrelations.Readers{
		ProcessDetails: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessDetailsRow, []recordrelations.Incomplete, error) {
			return rows, nil, nil
		},
	})
	var out *tools.ToolInvocationOut
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		out = &tools.ToolInvocationOut{}
		tc.Effects.Out = out
	}
	notice, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}).Render(t.Context(), "kicks/coordinator-process-finished.md",
		map[string]any{"commands_omitted": 2, "commands_omitted_since": late, "can_read": map[string]bool{"process_details": true}})
	testutil.FailErr(t, "render the notice", err)
	named := regexp.MustCompile("`(sqlite3 [^`]+)`").FindStringSubmatch(notice)
	if named == nil {
		t.Fatalf("the notice names no query:\n%s", notice)
	}
	const read = `sqlite3 -readonly "$db/records.db" `
	for name, tc := range map[string]struct {
		script string
		want   []string
	}{
		"the query of the notice":  {named[1], []string{"cmd-exited", "cmd-stopped"}},
		"every end":                {read + `"SELECT id, ended_at FROM process_details"`, []string{"cmd-early", "cmd-exited", "cmd-stopped"}},
		"exit codes alone":         {read + `"SELECT id, exit_code FROM process_details"`, []string{"cmd-early", "cmd-exited"}},
		"rows cut from the output": {read + `"SELECT id, ended_at FROM process_details" | head -n 1`, []string{"cmd-early"}},
		"a running command":        {read + `"SELECT id, ended_at, exit_code FROM process_details WHERE ended_at IS NULL"`, nil},
		"names alone":              {read + `"SELECT id, command FROM process_details"`, nil},
		"a count":                  {read + `"SELECT count(*) FROM process_details"`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			runRecordsCommand(t, f, tc.script)
			var ids []string
			for _, end := range out.ShownEnds {
				ids = append(ids, end.SourceID)
			}
			got := slices.Sorted(slices.Values(ids))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s shows %v, want %v", tc.script, got, tc.want)
			}
		})
	}
}
