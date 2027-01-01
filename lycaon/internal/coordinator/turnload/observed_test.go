package turnload

import "testing"

func TestObservedKind(t *testing.T) {
	cases := []struct {
		called       []string
		changedFiles bool
		want         string
	}{
		{nil, false, KindAnswerOnly},
		{[]string{"read", "grep"}, false, KindInspect},
		{[]string{"read", "command"}, false, KindRun},
		{[]string{"read", "command"}, true, KindChange},
		{[]string{"command", "edit"}, false, KindChange},
		{[]string{"command", "instruct_worker"}, true, KindDelegate},
		{[]string{"task"}, false, KindDelegate},
	}
	for _, c := range cases {
		if got := ObservedKind(c.called, c.changedFiles); got != c.want {
			t.Errorf("ObservedKind(%v, %v) = %q, want %q", c.called, c.changedFiles, got, c.want)
		}
	}
}
