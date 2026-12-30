package logoutline

import "testing"

func TestParseCEFExtensionUnescapesLeftToRightOnce(t *testing.T) {
	ext := `msg=C:\\new path=a\\=b real=x\=y multi=line1\nline2 cr=foo\rbar`
	got := parseCEFExtension(ext)

	cases := []struct {
		key  string
		want string
	}{
		{"msg", `C:\new`},
		{"path", `a\=b`},
		{"real", `x=y`},
		{"multi", "line1\nline2"},
		{"cr", "foo\rbar"},
	}
	for _, tc := range cases {
		if got[tc.key] != tc.want {
			t.Errorf("field %q = %q, want %q", tc.key, got[tc.key], tc.want)
		}
	}
}
