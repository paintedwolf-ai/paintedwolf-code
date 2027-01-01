package watchqueries

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

var (
	shippedWait = regexp.MustCompile(`\b(?:wait|watch) \{\{ \w+_records \}\} "([^"]+)"`)
	templateTag = regexp.MustCompile(`\{%.*?%\}|\{\{.*?\}\}`)
)

// An agent runs the waits that prompts give it as they stand, so the host must
// accept the query of each.
func TestEveryShippedWaitQueryCanBeWatched(t *testing.T) {
	records := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	packs := filepath.Join(testutil.CheckoutRoot(t), "lycaon/config/packs")
	found := 0
	testutil.FailErr(t, "read the packs", filepath.WalkDir(packs, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".md" {
			return err
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, wait := range shippedWait.FindAllStringSubmatch(string(text), -1) {
			found++
			query := strings.TrimSpace(templateTag.ReplaceAllString(wait[1], ""))
			if _, refusal := records.admit(t, records.request("$db/records.db", query)); refusal != nil {
				t.Errorf("%s: %s is refused with %s", filepath.Base(path), query, refusal.Reason)
			}
		}
		return nil
	}))
	if found == 0 {
		t.Fatal("no prompt gives a wait")
	}
}
