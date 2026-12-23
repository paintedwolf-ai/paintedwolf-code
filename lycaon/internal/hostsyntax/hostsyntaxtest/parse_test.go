package hostsyntaxtest_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every call NewToolCall emits reads back to the canonical arguments it
// encoded, so copy built by the host and copy checked by the parser share one
// grammar.
func TestParseToolCallInvertsNewToolCall(t *testing.T) {
	for _, name := range hostsyntaxtest.HostileNames() {
		for _, args := range []map[string]any{
			{"query": name},
			{"history": map[string]any{"message_id": name, "through_ord": 12, "format": "record"}},
			{"acknowledge_results": []string{name, "res-2"}},
			{"params": map[string]any{name: name, "n": 1.5}},
			{"flags": map[string]any{"on": true, "off": false, "none": nil, "empty": map[string]any{}}},
			{},
		} {
			for _, partial := range []bool{false, true} {
				text := hostsyntax.NewToolCall("tool_name", args, partial).String()
				got, err := hostsyntaxtest.ParseToolCall(text)
				if err != nil {
					t.Fatalf("ParseToolCall(%s): %v", text, err)
				}
				want := hostsyntax.CanonicalArgs(args)
				if len(want) == 0 {
					want = map[string]any{}
				}
				if got.Tool != "tool_name" || got.Partial != partial || !reflect.DeepEqual(got.Args, want) {
					t.Fatalf("ParseToolCall(%s) = %#v, want args %#v partial %t", text, got, want, partial)
				}
			}
		}
	}
}

func TestParseToolCallReadsPlaceholderSlots(t *testing.T) {
	got, err := hostsyntaxtest.ParseToolCall("`read_findings(finding_id=<finding id>, …)`")
	testutil.FailErr(t, "parse placeholder call", err)
	if got.Args["finding_id"] != hostsyntaxtest.Placeholder("finding id") || !got.Partial {
		t.Fatalf("got %#v", got)
	}
}

// Each form outside the grammar is refused rather than guessed at.
func TestParseToolCallRefusesOtherForms(t *testing.T) {
	for _, text := range []string{
		`read_findings(finding_id: 3)`,
		`read_findings(finding_id)`,
		`record_finding(summary, ref)`,
		`skills_read({"need":"x"})`,
		`recall(query=)`,
		`recall(query="open)`,
		`recall(query=term)`,
		`recall(query="a",)`,
		`recall(…, query="a")`,
		`recall(query="a" history={})`,
		`recall(query="a", query="b")`,
		`recall(history.after_ord=1, history=2)`,
		`recall(Query="a")`,
		`recall(q.-x=1)`,
		`recall(obj={key: 1})`,
		`recall(list=[1 2])`,
		`recall(slot=<>)`,
		`recall`,
		`(query="a")`,
	} {
		if got, err := hostsyntaxtest.ParseToolCall(text); err == nil {
			t.Errorf("ParseToolCall(%s) = %#v, want an error", text, got)
		}
	}
}
