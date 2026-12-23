package hostsyntax_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSealedValuesExposeGrammarAndCanonicalText(t *testing.T) {
	jsonVal, err := hostsyntax.NewJSON(map[string]any{"k": 1})
	testutil.FailErr(t, "NewJSON", err)
	call := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	shape := hostsyntax.NewCallShape("submit_verdict(verdict={verdict: APPROVED})")
	shell := hostsyntax.ShellCommand("ls", "a b")
	py := hostsyntax.PythonFolderPath("output", "a.txt")

	cases := []struct {
		name    string
		val     hostsyntax.Value
		grammar hostsyntax.Grammar
		want    string
	}{
		{"shell", shell, hostsyntax.GrammarShell, "ls 'a b'"},
		{"python", py, hostsyntax.GrammarPython, `os.path.join(os.environ["output"], "a.txt")`},
		{"tool_call", call, hostsyntax.GrammarToolCall, "`recall(query=\"handle:1\")`"},
		{"json", jsonVal, hostsyntax.GrammarJSON, `{"k":1}`},
	}
	for _, tc := range cases {
		if tc.val.Grammar() != tc.grammar {
			t.Errorf("%s: Grammar() = %q, want %q", tc.name, tc.val.Grammar(), tc.grammar)
		}
		if tc.val.String() != tc.want {
			t.Errorf("%s: String() = %q, want %q", tc.name, tc.val.String(), tc.want)
		}
	}

	var encodedShape hostsyntax.Encoded = shape
	if encodedShape.String() != "submit_verdict(verdict={verdict: APPROVED})" {
		t.Errorf("CallShape.String() = %q", encodedShape.String())
	}

	if got, want := call.Call(), `recall(query="handle:1")`; got != want {
		t.Errorf("ToolCall.Call() = %q, want %q", got, want)
	}
	if raw, err := call.MarshalText(); err != nil || string(raw) != call.String() {
		t.Errorf("ToolCall.MarshalText() = (%q, %v), want (%q, nil)", string(raw), err, call.String())
	}
	var zero hostsyntax.ToolCall
	if zero.Call() != "" || zero.String() != "" {
		t.Errorf("zero ToolCall = (%q, %q), want empty", zero.Call(), zero.String())
	}
}
