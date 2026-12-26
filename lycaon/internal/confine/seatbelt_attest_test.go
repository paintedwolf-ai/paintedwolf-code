//go:build darwin

package confine

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Unconfined processes fail positive membership attestation.
func TestAttestationDetectsUnconfined(t *testing.T) {
	// The test process has no applied profile.
	if member, _ := processSandboxed(); member {
		t.Fatal("an unsandboxed process must not report itself as sandboxed")
	}
	if err := attestConfined(); err == nil {
		t.Fatal("attestConfined must fail (detect not-sandboxed) in an unsandboxed process")
	}
}

func TestSBPLProfileCodec(t *testing.T) {
	t.Parallel()

	rawPath := "/tmp/a\xffb/c${x-$(echo 1)}9"
	p := sbplProfile{
		Source: "(version 1)\n(allow file-write* (subpath (param \"P0\")))\n",
		Params: []string{"P0", rawPath},
	}
	encoded, err := p.encode()
	testutil.FailErr(t, "encode", err)
	decoded, err := decodeSBPLProfile([]byte(encoded))
	testutil.FailErr(t, "decode", err)
	if decoded.Source != p.Source || len(decoded.Params) != len(p.Params) || decoded.Params[1] != rawPath {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, p)
	}
	var markerWriter sbplPathRuleWriter
	if got := sandboxMarkerRule("", &markerWriter); got != "" {
		t.Fatalf("empty marker rule = %q, want empty", got)
	}
	if got := sandboxMarkerRule("/tmp/mark", &markerWriter); got != "(allow file-write-data (literal \"/tmp/mark\"))\n" {
		t.Fatalf("ordinary marker rule = %q", got)
	}
	if got := sandboxMarkerRule("/tmp/a${HOME}b", &markerWriter); got != "(allow file-write-data (literal (param \"P0\")))\n" {
		t.Fatalf("special marker rule = %q", got)
	}

	for _, bad := range []struct {
		name string
		raw  string
	}{
		{"invalid json", "{"},
		{"empty source", `{"source":""}`},
		{"odd params", `{"source":"(version 1)\n","params":["P0"]}`},
	} {
		if _, err := decodeSBPLProfile([]byte(bad.raw)); err == nil {
			t.Errorf("decodeSBPLProfile(%s) succeeded, want error", bad.name)
		}
	}
}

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
