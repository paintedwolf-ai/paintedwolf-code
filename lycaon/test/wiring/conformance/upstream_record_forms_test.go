package conformance_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// coverUpstreamRecordForms counts the forms of the recorded upstream runs that
// the tool host replays. Each record is bound through the catalog, so a form
// counts only under the option it selects. A record that the catalog refuses,
// or that needs a terminal and so is not replayed, covers nothing.
func coverUpstreamRecordForms(t *testing.T, commands []toolcontract.CommandSpecification, coveredCommands, coveredForms map[string]bool) {
	t.Helper()
	suite, err := programtest.LoadUpstreamOracles()
	testutil.FailErr(t, "load recorded upstream runs", err)
	for _, record := range suite.Oracles {
		i := slices.IndexFunc(commands, func(command toolcontract.CommandSpecification) bool {
			return command.Name == record.Command
		})
		if i < 0 {
			t.Fatalf("recorded command %q is absent", record.Command)
		}
		if record.ExerciseKind == "pty_interactive" {
			continue
		}
		fields := commandprogram.Fields{{Value: record.Command}}
		for _, arg := range record.Argv {
			fields = append(fields, commandprogram.Field{Value: arg})
		}
		bound, err := (commandprogram.CatalogBinder{}).Bind(commands[i], fields)
		if err != nil {
			continue
		}
		coveredCommands[record.Command] = true
		for _, item := range bound.Items {
			if item.Option != nil {
				coveredForms[record.Command+":"+item.Option.Key] = true
			}
		}
	}
}
