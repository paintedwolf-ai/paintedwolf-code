package contract

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var (
	pythonRaise = regexp.MustCompile(`(?m)\b(?:raise|warn\()\s*(\w+(?:\.\w+)*\(.*|\S.*)$`)
	pythonProse = regexp.MustCompile(`"[^"\n]*\s[^"\n]*"`)
	pythonWord  = regexp.MustCompile(`_words\["(\w+)"\]`)
	pythonError = regexp.MustCompile(`"error":"(\w+)"`)
)

// An exception of Python's sqlite3 module that a session database raises takes
// its text from the pack: the module names an entry for each, the pack has no
// entry that nothing raises, and no exception carries a sentence of its own.
func TestDatabasePythonExceptionsTakeTheirTextFromThePack(t *testing.T) {
	t.Parallel()
	root := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal")
	module, err := os.ReadFile(filepath.Join(root, "pythonruntime", "sqlite_workspace.py"))
	contractcheck.FailErr(t, "read the module", err)
	session, err := os.ReadFile(filepath.Join(root, "portablepython", "workspace_session.go"))
	contractcheck.FailErr(t, "read the host side", err)
	data, err := config.Read(config.WorkspacePythonText)
	contractcheck.FailErr(t, "read the pack text", err)
	var words map[string]string
	contractcheck.FailErr(t, "parse the pack text", config.DecodeYAML(data, &words))

	raised := pythonRaise.FindAllString(string(module), -1)
	for _, line := range raised {
		if pythonProse.MatchString(line) {
			t.Errorf("exception carries its own text: %s", line)
		}
	}
	used := map[string]bool{}
	for _, match := range pythonWord.FindAllStringSubmatch(string(module), -1) {
		used[match[1]] = true
	}
	// The host names the entry when it answers with an error and no code.
	for _, match := range pythonError.FindAllStringSubmatch(string(session), -1) {
		used[match[1]] = true
	}
	if len(raised) == 0 || len(used) == 0 {
		t.Fatal("the module raises nothing")
	}
	if named, written := slices.Sorted(maps.Keys(used)), slices.Sorted(maps.Keys(words)); !slices.Equal(named, written) {
		t.Fatalf("the module names %v\nthe pack explains %v", named, written)
	}
}
