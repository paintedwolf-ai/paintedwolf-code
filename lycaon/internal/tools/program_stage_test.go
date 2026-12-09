package tools

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A reached command is dispatched only once a program stage table is
// published; it then runs under its table tool when the registry offers that
// tool for the command, and under the command itself otherwise.
func TestProgramStageFollowsThePublishedTable(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read catalog", err)
	operations, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "command operations", err)
	reg := NewDefaultRegistry()
	for _, name := range operations {
		testutil.FailErr(t, "offer "+name, reg.RegisterOperation(name))
	}
	table := map[string]string{}
	for _, disposition := range catalog.Tools {
		for _, form := range disposition.CommandForms {
			if form = strings.TrimSpace(form); form != "" {
				table[form] = strings.TrimSpace(disposition.Tool)
			}
		}
	}

	for _, spec := range catalog.Commands {
		if tool, ok := reg.ProgramStage(spec.Name); ok || tool != "" {
			t.Fatalf("%s is dispatched as %q before any table is published", spec.Name, tool)
		}
	}
	reg.SetProgramStageTools(nil)
	for _, spec := range catalog.Commands {
		if tool, ok := reg.ProgramStage(spec.Name); !ok || tool != spec.Name {
			t.Fatalf("%s under an empty table = %q, %v; want its own command", spec.Name, tool, ok)
		}
	}
	reg.SetProgramStageTools(table)
	offered := 0
	for _, spec := range catalog.Commands {
		tool, ok := reg.ProgramStage(spec.Name)
		if !ok {
			t.Fatalf("%s is not dispatched under a published table", spec.Name)
		}
		_, offeredForCommand := reg.ProgramStageOperation(table[spec.Name], spec.Name)
		want := spec.Name
		if offeredForCommand {
			want = table[spec.Name]
			offered++
		}
		if tool != want {
			t.Fatalf("%s stage tool = %q, want %q", spec.Name, tool, want)
		}
	}
	if offered == 0 {
		t.Fatal("no catalog command runs under an offered operation")
	}
}
