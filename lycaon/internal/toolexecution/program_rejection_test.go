package toolexecution

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestNativeRejectionPreservesActualOwnerCodeOperandAndNestedLocation(t *testing.T) {
	invocation, _ := frameFixture(t)
	invocation.Span = toolcontract.SourceSpan{StartByte: 4, EndByte: 12, Line: 2, Column: 3}
	definition := nativeDefinition(t, "read")
	bound, err := toolcontract.BindOperation(definition, invocation, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
	testutil.FailErr(t, "bind actual operation", err)
	rejected := &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"path": "missing-fixture", "expected_form": "cat -- <path>"}}
	wrapped := errors.Join(errors.New("diagnostic context"), rejected)
	raised := rejected
	completed := completeNativeRejection(bound, wrapped)
	rejected = toolrejection.AsToolReject(completed)
	if len(raised.Data) != 2 || raised.OwnerRef != "" {
		t.Fatalf("the raised refusal was changed: %+v", raised)
	}
	if !errors.Is(completed, raised) || rejected.OwnerRef != definition.Facts().Contract.Owner || rejected.Code != policycode.ToolArgsInvalid || rejected.Data["path"] != "missing-fixture" || rejected.Data["expected_form"] != "cat -- <path>" || rejected.Data["source_line"] != 2 {
		t.Fatalf("owner attribution lost actual facts: %+v", rejected)
	}
	nested := &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, OwnerRef: "filesystem", Data: map[string]any{"source_line": 8, "source_start_byte": 30}}
	nested = toolrejection.AsToolReject(completeNativeRejection(bound, nested))
	_, mixed := nested.Data["source_end_byte"]
	if mixed || nested.Data["source_line"] != 8 || nested.Data["source_start_byte"] != 30 {
		t.Fatal("operation attribution overwrote a more precise owner location")
	}
	for _, unchanged := range []error{rejected, errors.New("ordinary failure")} {
		operation := bound
		if unchanged == error(rejected) {
			operation = toolcontract.BoundOperation{}
		}
		if got := completeNativeRejection(operation, unchanged); got != unchanged {
			t.Fatalf("%v became %v without an operation or a refusal", unchanged, got)
		}
	}
}

// A producer may hand one refusal to several operations, as the file shared by
// the statements of a group does. Each operation shows its own place.
func TestOperationsThatShareARefusalNameTheirOwnPlaces(t *testing.T) {
	invocation, _ := frameFixture(t)
	definition := nativeDefinition(t, "read")
	shared := &toolrejection.ToolReject{Code: policycode.WritePathDenied, Data: map[string]any{"path": "out"}}
	for line := 1; line <= 3; line++ {
		invocation.Span = toolcontract.SourceSpan{StartByte: 10 * line, EndByte: 10*line + 5, Line: line, Column: 1}
		bound, err := toolcontract.BindOperation(definition, invocation, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
		testutil.FailErr(t, "bind operation", err)
		if got := toolrejection.AsToolReject(completeNativeRejection(bound, shared)); got.Data["source_line"] != line || got.Data["source_start_byte"] != 10*line {
			t.Errorf("the operation on line %d shows %+v", line, got.Data)
		}
	}
}
