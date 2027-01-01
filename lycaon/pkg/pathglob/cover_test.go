package pathglob_test

import (
	"regexp"
	"slices"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/pathglob"
	"github.com/lycaon/lycaon/pkg/pathglob/pathglobtest"
)

func TestCoverFollowsTheSharedTable(t *testing.T) {
	for _, tc := range pathglobtest.Covers() {
		cover, err := pathglob.NewCover(tc.Below, tc.Pattern)
		if err != nil {
			t.Fatalf("NewCover(%q, %q): %v", tc.Below, tc.Pattern, err)
		}
		if got := cover.Covers(tc.Path); got != tc.Want {
			t.Errorf("%q below %q covers %q = %v, want %v", tc.Pattern, tc.Below, tc.Path, got, tc.Want)
		}
		expression := regexp.MustCompile("(?s)" + cover.Expression())
		if got := expression.MatchString(norm.NFD.String(tc.Path)); got != (tc.Want || pathglobtest.Wider(tc)) {
			t.Errorf("expression %s matches %q = %v, want %v", expression, tc.Path, got, tc.Want)
		}
	}
	for _, pattern := range []string{"", "/", ".", "a/.."} {
		if _, err := pathglob.NewCover("/", pattern); err == nil {
			t.Errorf("NewCover accepted %q", pattern)
		}
	}
}

func TestCoverIgnoresCaseWhereNamesDo(t *testing.T) {
	for _, tc := range slices.Concat(pathglobtest.Covers(), pathglobtest.AnyCase()) {
		cover, err := pathglob.NewCover(tc.Below, tc.Pattern)
		if err != nil {
			t.Fatalf("NewCover(%q, %q): %v", tc.Below, tc.Pattern, err)
		}
		if got := cover.IgnoringCase().Covers(tc.Path); got != tc.Want {
			t.Errorf("%q below %q covers %q = %v, want %v", tc.Pattern, tc.Below, tc.Path, got, tc.Want)
		}
		expression := regexp.MustCompile("(?is)" + cover.Expression())
		if got := expression.MatchString(norm.NFD.String(tc.Path)); got != (tc.Want || pathglobtest.Wider(tc)) {
			t.Errorf("expression %s matches %q = %v, want %v", expression, tc.Path, got, tc.Want)
		}
	}
}

// Equal progress means that a folder can move between two places without
// taking a name out of the pattern.
func TestCoverProgressTellsWhetherAMoveChangesWhatIsCovered(t *testing.T) {
	for _, tc := range []struct {
		pattern, from, to string
		same, open        bool
	}{
		{".env", "/p/a", "/elsewhere/b", true, true},
		{"/p/**/key", "/p/a", "/p/b/c", true, true},
		{"/p/**/key", "/p/a", "/q/a", false, true},
		{"/p/secrets/**", "/p/secrets", "/p/other", false, true},
		{"/p/secrets/key", "/p", "/q", false, true},
		{"/p/secrets/key", "/p/src", "/p/lib", true, false},
	} {
		cover, err := pathglob.NewCover("/", tc.pattern)
		testutil.FailErr(t, "pathglob.NewCover failed", err)
		from, to := cover.At(tc.from), cover.At(tc.to)
		if (from == to) != tc.same || from.Open() != tc.open {
			t.Errorf("%q from %q to %q: same %v, open %v", tc.pattern, tc.from, tc.to, from == to, from.Open())
		}
	}
}
