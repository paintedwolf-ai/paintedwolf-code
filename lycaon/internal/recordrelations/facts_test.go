package recordrelations_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// The host decides by the class of an act. A row that took over from a tool has
// every class of the tool, so no decision about the tool is lost for the row, and
// its facts and its class say the same.
func TestAnOperationHasEveryClassOfTheToolsItTookOverFrom(t *testing.T) {
	compared := 0
	for _, id := range recordrelations.WriteOperations() {
		op, _ := recordrelations.OperationNamed(id)
		for _, tool := range op.ReleasedTools {
			classes := toolcontract.ClassesOf(tool)
			if classes == 0 {
				continue
			}
			compared++
			if !toolcontract.IsClass(id, classes) {
				t.Errorf("%s has classes %b, and %s, whose place it took, had %b", id, toolcontract.ClassesOf(id), tool, classes)
			}
		}
		starts := recordrelations.InvocationClassesOf(id).StartsRound
		if class := toolcontract.IsClass(id, toolcontract.ClassStartsWorkerRound); class != starts {
			t.Errorf("%s: starts a worker's round is %t by its class and %t by its facts", id, class, starts)
		}
	}
	if compared == 0 {
		t.Fatal("no operation names a released tool that has a class")
	}
}
