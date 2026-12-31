package objective

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// observeSuite writes the stream one byte at a time, as no owner promises whole
// events in a write.
func observeSuite(t *testing.T, output, selector string) (int, string, bool) {
	t.Helper()
	stream := NewSuiteStream(selector)
	_, err := io.Copy(stream, iotest.OneByteReader(strings.NewReader(output)))
	testutil.FailErr(t, "write suite stream", err)
	return stream.Observation()
}

func TestSuiteProtocolRequiresExecutedSelectedTest(t *testing.T) {
	run := `{"Action":"run","Package":"game","Test":"TestMove"}` + "\n"
	pass := `{"Action":"pass","Package":"game","Test":"TestMove"}` + "\n"
	skip := `{"Action":"skip","Package":"game","Test":"TestMove"}` + "\n"
	fail := `{"Action":"fail","Package":"game","Test":"TestMove"}` + "\n"
	pkg := `{"Action":"pass","Package":"game"}` + "\n"
	for _, c := range []struct {
		name, output, selector string
		count                  int
		verdict                string
		skipped                bool
	}{
		{"passed", run + pass + pkg, "game::TestMove", 1, "pass", false},
		{"failed", run + fail + pkg, "game", 1, "fail", false},
		{"empty", pkg, "game", 0, "pass", false},
		{"other selector", run + pass + pkg, "game::Other", 0, "pass", false},
		{"skipped", run + skip + pkg, "game", 0, "pass", true},
		{"unterminated", run + pass, "game", 0, "", false},
		{"no start", pass + pkg, "game", 0, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, v, skipped := observeSuite(t, c.output, c.selector)
			if n != c.count || v != c.verdict || skipped != c.skipped {
				t.Fatalf("%d %q %v", n, v, skipped)
			}
		})
	}
	for _, c := range []struct {
		cmd string
		ok  bool
	}{{"go test -json ./...", true}, {"external -- go test -json ./...", true}, {"cat suite.json", false}, {"go test -json | cat", false}, {"go test -json -exec fake", false}} {
		if got := GoJSONChecker(c.cmd); got != c.ok {
			t.Errorf("checker %q=%t", c.cmd, got)
		}
	}
}

func TestSuiteProtocolStickyFailureAcrossRepeatedRuns(t *testing.T) {
	run := `{"Action":"run","Package":"game","Test":"TestMove"}` + "\n"
	fail := `{"Action":"fail","Package":"game","Test":"TestMove"}` + "\n"
	pass := `{"Action":"pass","Package":"game","Test":"TestMove"}` + "\n"
	pkgFail := `{"Action":"fail","Package":"game"}` + "\n"
	output := run + fail + run + pass + pkgFail

	for _, selector := range []string{"game::TestMove", "game"} {
		t.Run(selector, func(t *testing.T) {
			count, verdict, skipped := observeSuite(t, output, selector)
			if count != 1 || verdict != "fail" || skipped {
				t.Fatalf("selector %q: count=%d verdict=%q skipped=%v, want 1 fail false", selector, count, verdict, skipped)
			}
		})
	}
}
