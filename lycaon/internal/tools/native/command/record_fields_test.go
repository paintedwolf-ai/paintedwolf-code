package command

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field a command result states is a column of a process relation or a
// recorded drop.
func TestCommandOutputIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[commandOutputResult]()},
		recordtest.Rows{
			reflect.TypeFor[confine.EgressHost]():     recordrelations.Network,
			reflect.TypeFor[confine.Report]():         recordrelations.Confinement,
			reflect.TypeFor[confine.SandboxRefusal](): recordrelations.SandboxRefusals,
			reflect.TypeFor[bgprocess.OutputChunk]():  recordrelations.Output,
		},
		recordrelations.ProcessDetails, recordrelations.Output, recordrelations.Network,
		recordrelations.Confinement, recordrelations.SandboxRefusals)
}
