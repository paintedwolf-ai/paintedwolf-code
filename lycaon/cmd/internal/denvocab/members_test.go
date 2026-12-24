package denvocab

import "testing"

func TestToScreamingSnake(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"SessionStatus":           "SESSION_STATUS",
		"CLIOpenAction":           "CLI_OPEN_ACTION",
		"LLMCallStatus":           "LLM_CALL_STATUS",
		"utf-8":                   "UTF_8",
		"watch.updated":           "WATCH_UPDATED",
		"REPORT_FENCE_UNREADABLE": "REPORT_FENCE_UNREADABLE",
		"2fa":                     "_2FA",
	}
	for in, want := range cases {
		if got := Key(in); got != want {
			t.Fatalf("Key(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMembersPreserveValuesAndRefuseAmbiguousKeys(t *testing.T) {
	values := []string{"filesTabs", "files-tree", "2fa"}
	members, err := Members("Example", values)
	if err != nil || len(members) != len(values) {
		t.Fatalf("members %v, error %v", members, err)
	}
	for i, member := range members {
		if member.Value != values[i] || member.Key != Key(values[i]) {
			t.Errorf("member %d = %+v for %q", i, member, values[i])
		}
	}
	for _, invalid := range [][]string{nil, {""}, {"!"}, {"a", "a"}, {"filesTabs", "files-tabs"}} {
		if _, err := Members("Example", invalid); err == nil {
			t.Errorf("ambiguous vocabulary %q accepted", invalid)
		}
	}
}
