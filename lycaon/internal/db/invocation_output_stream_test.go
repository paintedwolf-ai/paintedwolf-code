package db

import "testing"

func TestInvocationOutputStreamGroupsFromIndependentInputs(t *testing.T) {
	cases := []struct {
		stream            InvocationOutputStream
		process           bool
		awaitsPublication bool
	}{
		{stream: "stdout", process: true, awaitsPublication: true},
		{stream: "stderr", process: true, awaitsPublication: true},
		{stream: "detail", process: false, awaitsPublication: true},
		{stream: "source", process: false, awaitsPublication: false},
		{stream: "arguments", process: false, awaitsPublication: false},
		{stream: "", process: false, awaitsPublication: false},
		{stream: "unknown_stream", process: false, awaitsPublication: false},
	}
	for _, tc := range cases {
		if got := tc.stream.IsProcess(); got != tc.process {
			t.Fatalf("InvocationOutputStream(%q).IsProcess() = %t, want %t", tc.stream, got, tc.process)
		}
		if got := tc.stream.IsAwaitsPublication(); got != tc.awaitsPublication {
			t.Fatalf("InvocationOutputStream(%q).IsAwaitsPublication() = %t, want %t", tc.stream, got, tc.awaitsPublication)
		}
	}
}
