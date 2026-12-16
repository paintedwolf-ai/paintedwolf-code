package sourcenav

import (
	"testing"
)

func TestBrokenSyntaxCannotProveNoCallers(t *testing.T) {
	for path, src := range map[string]string{"bad.go": "package bad\nfunc broken( { target() }", "bad.py": "def broken(:\n    target()\n"} {
		if capture, err := repomapCaptureAnalyzer(t.Context(), path, []byte(src)); err == nil || len(capture.Calls) != 0 || len(capture.Definitions) != 0 {
			t.Fatalf("delivered broken %s as authoritative: %+v %v", path, capture, err)
		}
	}
}
