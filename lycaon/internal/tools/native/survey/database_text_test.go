package survey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A file whose text was not kept is read again only as the file it was listed
// as. Anything else is left out as changed, and the other files still answer.
func TestDatabaseReadsOnlyThePinnedTextAgain(t *testing.T) {
	root := orderProject(t)
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	for name, change := range map[string]func(path string) error{
		"edited":  func(path string) error { return os.WriteFile(path, []byte("def later(): pass\n"), 0600) },
		"deleted": os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, "m19.py")
			original, err := os.ReadFile(path)
			testutil.FailErr(t, "original", err)
			defer func() { testutil.FailErr(t, "restore", os.WriteFile(path, original, 0600)) }()
			v, src, _ := scopedSourceWithin(t, root, tc, toolcontract.ProgramMemoryLimits{Working: 256 << 20, State: 400 << 10})
			files, err := v.Files(t.Context(), graph.ReadsPath)
			testutil.FailErr(t, "listing", err)
			testutil.FailErr(t, "change", change(path))
			for _, f := range files {
				text, err := v.Read(t.Context(), f)
				if f.Path != "m19.py" {
					testutil.FailErr(t, "read "+f.Path, err)
					if databaseFile(t.Context(), f.Path, string(text)) != f {
						t.Fatalf("%s read as other text than was listed", f.Path)
					}
				} else if !errors.Is(err, graph.ErrSourceChanged) {
					t.Fatalf("changed file read %d bytes, %v", len(text), err)
				}
			}
			snap, err := src.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "definitions", err)
			if n := diagnosticCounts(snap.Tables)["source_changed"]; n != 1 {
				t.Fatalf("%d files changed, want 1: %v", n, snap.Tables["diagnostics"])
			}
			for _, row := range snap.Tables["definitions"] {
				if strings.Contains(fmt.Sprint(row), "later") {
					t.Fatalf("answer mixes in later text: %v", row)
				}
			}
		})
	}
}
