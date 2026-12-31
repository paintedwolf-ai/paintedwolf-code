package contract

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

var pythonError = regexp.MustCompile(`"error":"(\w+)"`)

type pythonExceptionScan struct {
	raiseOrWarnCount int
	inlineTexts      []string
	wordKeys         map[string]bool
}

func scanPythonExceptionTexts(t *testing.T, src []byte) pythonExceptionScan {
	t.Helper()
	entry := grammars.DetectLanguageByName("python")
	if entry == nil {
		t.Fatal("python grammar not registered")
	}
	lang := entry.Language()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	contractcheck.FailErr(t, "parse python module", err)
	defer tree.Release()

	scan := pythonExceptionScan{wordKeys: map[string]bool{}}

	isWarnCall := func(n *gotreesitter.Node) bool {
		if n.Type(lang) != "call" {
			return false
		}
		fn := n.ChildByFieldName("function", lang)
		if fn == nil {
			return false
		}
		switch fn.Type(lang) {
		case "identifier":
			return fn.Text(src) == "warn"
		case "attribute":
			attr := fn.ChildByFieldName("attribute", lang)
			return attr != nil && attr.Text(src) == "warn"
		default:
			return false
		}
	}

	unquotePythonString := func(raw string) (string, bool) {
		for _, quote := range []string{`"""`, `'''`, `"`, `'`} {
			if len(raw) >= 2*len(quote) && strings.HasPrefix(raw, quote) && strings.HasSuffix(raw, quote) {
				return raw[len(quote) : len(raw)-len(quote)], true
			}
		}
		return "", false
	}

	var inspectRaiseOrWarn func(n *gotreesitter.Node)
	inspectRaiseOrWarn = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "subscript":
			// Subscript keys select dictionary/pack entries (e.g. _words["uri"],
			// result["error"]), not inline prose text.
			inspectRaiseOrWarn(n.ChildByFieldName("value", lang))
			return
		case "string", "concatenated_string":
			scan.inlineTexts = append(scan.inlineTexts, n.Text(src))
			return
		}
		for _, child := range n.Children() {
			inspectRaiseOrWarn(child)
		}
	}

	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "raise_statement":
			scan.raiseOrWarnCount++
			inspectRaiseOrWarn(n)
		case "call":
			if isWarnCall(n) {
				scan.raiseOrWarnCount++
				inspectRaiseOrWarn(n.ChildByFieldName("arguments", lang))
			}
		case "subscript":
			val := n.ChildByFieldName("value", lang)
			key := n.ChildByFieldName("subscript", lang)
			if val != nil && val.Text(src) == "_words" && key != nil && key.Type(lang) == "string" {
				if name, ok := unquotePythonString(key.Text(src)); ok && name != "" {
					scan.wordKeys[name] = true
				}
			}
		}
		for _, child := range n.Children() {
			walk(child)
		}
	}
	walk(tree.RootNode())
	return scan
}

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

	scan := scanPythonExceptionTexts(t, module)
	for _, inline := range scan.inlineTexts {
		t.Errorf("exception carries its own text: %s", inline)
	}
	used := maps.Clone(scan.wordKeys)
	// The host names the entry when it answers with an error and no code.
	for _, match := range pythonError.FindAllStringSubmatch(string(session), -1) {
		used[match[1]] = true
	}
	if scan.raiseOrWarnCount == 0 || len(used) == 0 {
		t.Fatal("the module raises nothing")
	}
	if named, written := slices.Sorted(maps.Keys(used)), slices.Sorted(maps.Keys(words)); !slices.Equal(named, written) {
		t.Fatalf("the module names %v\nthe pack explains %v", named, written)
	}
}

func TestPythonExceptionTextScannerDetectsMultilineAndSingleQuotedProse(t *testing.T) {
	t.Parallel()
	src := []byte(`
def f():
    raise ProgrammingError(_words["uri"])
    raise ProgrammingError(_words['options'])
    raise DatabaseError('single quoted prose')
    raise ValueError(
        "multiline double quoted prose"
    )
    _warnings.warn(
        'multiline single quoted warning',
        UserWarning,
    )
`)
	scan := scanPythonExceptionTexts(t, src)
	if scan.raiseOrWarnCount != 5 {
		t.Fatalf("raiseOrWarnCount = %d, want 5", scan.raiseOrWarnCount)
	}
	if got := slices.Sorted(maps.Keys(scan.wordKeys)); !slices.Equal(got, []string{"options", "uri"}) {
		t.Fatalf("wordKeys = %v, want [options uri]", got)
	}
	if len(scan.inlineTexts) != 3 {
		t.Fatalf("inlineTexts = %v, want 3 inline exception/warning strings", scan.inlineTexts)
	}
}
