package evidence

import "testing"

func TestHostKey(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://Example.COM/a", "example.com"},
		{"http://docs.example.com:8080/x", "docs.example.com"},
		{"not a url", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := HostKey(tc.raw); got != tc.want {
			t.Fatalf("HostKey(%q)=%q want %q", tc.raw, got, tc.want)
		}
	}
}
