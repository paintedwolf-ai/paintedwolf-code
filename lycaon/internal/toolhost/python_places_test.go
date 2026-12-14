package toolhost

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCommandPythonReferencePlaces(t *testing.T) {
	const a = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"
	const b = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000002}}"
	file := pythonruntime.ReferencePlace{Kind: "file", Path: "result.txt", Count: 1}
	resp := &portablepython.ToolResponse{ExecutionID: "e", Stdout: a + a, Stderr: b, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}, {Kind: "stderr", Count: 1}, file}}
	var out tools.ToolInvocationOut
	recordCommandPythonPlaces(nil, resp)
	recordCommandPythonPlaces(&out, &portablepython.ToolResponse{ExecutionID: "empty"})
	recordCommandPythonPlaces(&out, resp)
	recordCommandPythonPlaces(&out, &portablepython.ToolResponse{ExecutionID: resp.ExecutionID, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 9}}})
	got := out.Facts.PythonUnresolvedPlaces
	if len(got) != 1 || got[0].ExecutionID != "e" || !reflect.DeepEqual(got[0].Places, []pythonruntime.ReferencePlace{file}) || !reflect.DeepEqual(got[0].StreamReferences, map[string]struct{}{a: {}, b: {}}) {
		t.Fatal("collector lost file places, stream identities or duplicate-ID semantics")
	}
}
