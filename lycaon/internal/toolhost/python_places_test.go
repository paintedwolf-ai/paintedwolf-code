package toolhost

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestPythonResponsePlaceCollectors(t *testing.T) {
	const a = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"
	const b = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000002}}"
	file := pythonruntime.ReferencePlace{Kind: "file", Path: "result.txt", Count: 1}
	resp := &portablepython.ToolResponse{ExecutionID: "e", Stdout: a + a, Stderr: b, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}, {Kind: "stderr", Count: 1}, file}}
	for _, tc := range []struct {
		name    string
		collect func(*tools.ToolInvocationOut, *portablepython.ToolResponse)
		places  []pythonruntime.ReferencePlace
		tokens  map[string]struct{}
	}{
		{"direct", recordDirectPythonPlaces, resp.UnresolvedPlaces, nil},
		{"command", recordCommandPythonPlaces, []pythonruntime.ReferencePlace{file}, map[string]struct{}{a: {}, b: {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out tools.ToolInvocationOut
			tc.collect(nil, resp)
			tc.collect(&out, &portablepython.ToolResponse{ExecutionID: "empty"})
			tc.collect(&out, resp)
			tc.collect(&out, &portablepython.ToolResponse{ExecutionID: resp.ExecutionID, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 9}}})
			got := out.Facts.PythonUnresolvedPlaces
			if len(got) != 1 || got[0].ExecutionID != "e" || !reflect.DeepEqual(got[0].Places, tc.places) || !reflect.DeepEqual(got[0].StreamReferences, tc.tokens) {
				t.Fatal("collector lost entry-specific places, stream identities or duplicate-ID semantics")
			}
		})
	}
}
