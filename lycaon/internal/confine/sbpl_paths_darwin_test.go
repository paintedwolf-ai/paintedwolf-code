//go:build darwin

package confine

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSBPLProfileCodec(t *testing.T) {
	t.Parallel()

	p := sbplProfile{
		Source: "(version 1)\n(allow file-write* (subpath (param \"P0\")))\n",
		Params: []string{"P0", "/tmp/a${x-$(echo 1)}9"},
	}
	encoded, err := p.encode()
	testutil.FailErr(t, "encode", err)
	decoded, err := decodeSBPLProfile([]byte(encoded))
	testutil.FailErr(t, "decode", err)
	if decoded.Source != p.Source || len(decoded.Params) != len(p.Params) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, p)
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
