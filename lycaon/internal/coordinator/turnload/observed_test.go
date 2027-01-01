package turnload

import "testing"

func TestObservedKind(t *testing.T) {
	cases := []struct {
		called []string
		did    Observed
		want   string
	}{
		{nil, Observed{}, KindAnswerOnly},
		{[]string{"read", "grep"}, Observed{}, KindInspect},
		{[]string{"read", "command"}, Observed{}, KindRun},
		{[]string{"read", "command"}, Observed{ChangedFiles: true}, KindChange},
		{[]string{"command", "edit"}, Observed{}, KindChange},
		{[]string{"command"}, Observed{ChangedFiles: true, DirectedWorker: true}, KindDelegate},
		{[]string{"task"}, Observed{}, KindDelegate},
	}
	for _, c := range cases {
		if got := ObservedKind(c.called, c.did); got != c.want {
			t.Errorf("ObservedKind(%v, %+v) = %q, want %q", c.called, c.did, got, c.want)
		}
	}
}
