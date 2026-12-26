//go:build darwin

package confine

import "testing"

func TestApplySeatbeltRejectsMalformedInputsBeforeSyscall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		profile sbplProfile
	}{
		{"odd params", sbplProfile{Source: "(version 1)\n", Params: []string{"P0"}}},
		{"nul in source", sbplProfile{Source: "(version 1)\x00"}},
		{"nul in param", sbplProfile{Source: "(version 1)\n", Params: []string{"P0", "/tmp/a\x00b"}}},
	}
	for _, tc := range cases {
		if err := applySeatbelt(tc.profile); err == nil {
			t.Errorf("applySeatbelt(%s) succeeded, want error", tc.name)
		}
	}
}
