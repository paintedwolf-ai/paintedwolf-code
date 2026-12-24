package fseffect

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStagedNameIsAlwaysAUsableName(t *testing.T) {
	folder := t.TempDir()
	for _, target := range []string{"a", ".env", "a+b(1).txt", strings.Repeat("n", 255), "x" + strings.Repeat("ü", 127)} {
		name := StagedName(target)
		if !utf8.ValidString(name) {
			t.Errorf("name for %q is not text: %q", target, name)
		}
		testutil.FailErr(t, "create staged name", os.WriteFile(filepath.Join(folder, name), nil, 0o600))
		pattern := regexp.MustCompile("^" + StagedNamePattern(target, regexp.QuoteMeta) + "$")
		if !pattern.MatchString(name) || pattern.MatchString(StagedName("other")) {
			t.Errorf("pattern %s does not single out %q", pattern, name)
		}
	}
}
