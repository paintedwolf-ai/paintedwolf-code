package turnload

import "testing"

func TestObservedKind(t *testing.T) {
	cases := []struct {
		called  []string
		changed bool
		want    string
	}{
		{nil, false, KindAnswerOnly},
		{[]string{"source_history"}, false, KindInspect},
		{[]string{"source_history", "command"}, false, KindRun},
		{[]string{"command"}, true, KindChange},
		{[]string{"restore_version"}, true, KindChange},
		{[]string{"restore_version"}, false, KindInspect},
		{[]string{"command", "instruct_worker"}, true, KindDelegate},
		{[]string{"task"}, false, KindDelegate},
	}
	for _, c := range cases {
		if got := ObservedKind(c.called, c.changed); got != c.want {
			t.Errorf("ObservedKind(%v, %v) = %q, want %q", c.called, c.changed, got, c.want)
		}
	}
}
