package watchqueries

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

var (
	templateTag = regexp.MustCompile(`\{%.*?%\}|\{\{.*?\}\}`)
	// A wait or a watch on one line, up to the query in its last quotes.
	shippedWait = regexp.MustCompile("\\b(?:wait|watch) [^`\\n]*?\"\\s*((?:SELECT|WITH)\\b[^\"`\\n]*)\"")
	// The same without a word about how the query is quoted.
	anyWait      = regexp.MustCompile("\\b(?:wait|watch) [^`\\n]*?['\"]\\s*(?:SELECT|WITH)\\b")
	queryOperand = regexp.MustCompile(`^\s*(?:SELECT|WITH)\b`)
)

// waitsIn returns the queries of the waits that a text gives.
func waitsIn(t *testing.T, file, text string) []string {
	t.Helper()
	var queries []string
	for _, wait := range shippedWait.FindAllStringSubmatch(text, -1) {
		queries = append(queries, wait[1])
	}
	if all := len(anyWait.FindAllString(text, -1)); all != len(queries) {
		t.Errorf("%s: %d of %d waits can be read; write the query in double quotes", file, len(queries), all)
	}
	return queries
}

// waitsInNode returns those of every text and every program in a YAML document.
func waitsInNode(t *testing.T, file string, node *yaml.Node) []string {
	t.Helper()
	if node.Kind == yaml.ScalarNode {
		return waitsIn(t, file, node.Value)
	}
	var queries []string
	program := false
	for _, child := range node.Content {
		if node.Kind == yaml.SequenceNode && child.Kind == yaml.ScalarNode {
			program = program || child.Value == "wait" || child.Value == "watch"
			if program && queryOperand.MatchString(child.Value) {
				queries = append(queries, child.Value)
				continue
			}
		}
		queries = append(queries, waitsInNode(t, file, child)...)
	}
	return queries
}

// An agent runs the waits that our texts give it as they stand, so the host must
// accept the query of each.
func TestEveryShippedWaitQueryCanBeWatched(t *testing.T) {
	records := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	packs := filepath.Join(testutil.CheckoutRoot(t), "lycaon/config/packs")
	found := map[string]int{}
	testutil.FailErr(t, "read the packs", filepath.WalkDir(packs, func(path string, entry os.DirEntry, err error) error {
		kind := filepath.Ext(path)
		if err != nil || entry.IsDir() || kind != ".md" && kind != ".yaml" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, _ := filepath.Rel(packs, path)
		var queries []string
		if kind == ".md" {
			queries = waitsIn(t, file, string(raw))
		} else {
			for documents := yaml.NewDecoder(bytes.NewReader(raw)); ; {
				var document yaml.Node
				if err := documents.Decode(&document); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					return err
				}
				queries = append(queries, waitsInNode(t, file, &document)...)
			}
		}
		for _, query := range queries {
			found[kind]++
			query = strings.TrimSpace(templateTag.ReplaceAllString(query, ""))
			if _, refusal := records.admit(t, records.request("$db/records.db", query)); refusal != nil {
				t.Errorf("%s: %s is refused with %s", file, query, refusal.Reason)
			}
		}
		return nil
	}))
	if found[".md"] == 0 || found[".yaml"] == 0 {
		t.Fatalf("waits by kind of file: %v", found)
	}
}
