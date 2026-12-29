package oarcore

import "testing"

func TestCountCopyBranchesIgnoresContradictoryNestedBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		source    string
		guard     string
		wantSet   int
		wantEmpty int
		wantBoth  int
	}{
		{
			name:      "opposite guard inside set branch is dead",
			source:    "{% if guard %}{% if not guard %}{{ x }}{% endif %}{% endif %}",
			guard:     "guard",
			wantSet:   0,
			wantEmpty: 0,
			wantBoth:  0,
		},
		{
			name:      "set guard inside empty branch is dead",
			source:    "{% if not guard %}{% if guard %}{{ x }}{% else %}{{ x }}{% endif %}{% endif %}",
			guard:     "guard",
			wantSet:   0,
			wantEmpty: 1,
			wantBoth:  0,
		},
		{
			name:      "opposite non-guard condition is dead",
			source:    "{% if flag %}{% if not flag %}{{ x }}{% endif %}{% endif %}",
			guard:     "guard",
			wantSet:   0,
			wantEmpty: 0,
			wantBoth:  0,
		},
		{
			name:      "same guard nested stays counted",
			source:    "{% if guard %}{% if guard %}{{ x }}{% endif %}{% endif %}",
			guard:     "guard",
			wantSet:   1,
			wantEmpty: 0,
			wantBoth:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CountCopyBranches(tc.source, tc.guard)
			if err != nil {
				t.Fatalf("CountCopyBranches: %v", err)
			}
			c := got["x"]
			if c.WhenSet != tc.wantSet || c.WhenEmpty != tc.wantEmpty || c.Either != tc.wantBoth {
				t.Fatalf("x = %+v, want {WhenSet:%d WhenEmpty:%d Either:%d}", c, tc.wantSet, tc.wantEmpty, tc.wantBoth)
			}
		})
	}
}
