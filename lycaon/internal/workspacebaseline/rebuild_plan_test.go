package workspacebaseline

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReplacedParentsDecideBeforeDescendants(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}
	row := func(name string, f File) restoreEntry {
		return restoreEntry{Entry: Entry{RootID: "root", ScopeRel: name, Path: name, File: f}, rel: filepath.FromSlash(name)}
	}
	original := row("item/nested/leaf", File{SHA256: "original"})
	parent := row("item", File{Mode: uint32(os.ModeSymlink), LinkTarget: "other"})
	behind := row("item/nested/leaf", File{SHA256: "unrelated"})
	extra := row("item/other", File{SHA256: "unrelated"})
	baseline := func(visit func(Entry) error) error { return visit(original.Entry) }
	var first []resultEntry
	for _, rows := range [][]restoreEntry{{parent, behind, extra}, {extra, behind, parent}} {
		got, err := resolveEntries(t.Context(), roots, rows, baseline, nil)
		testutil.FailErr(t, "resolve entries", err)
		if len(got) != 3 || got[0].File.LinkTarget != "other" || got[0].base == nil || !os.FileMode(got[0].base.Mode).IsDir() || got[1].ScopeRel != "item/nested" || !got[1].File.Deleted || !got[2].File.Deleted || got[2].base == nil || got[2].base.SHA256 != "original" {
			t.Fatalf("end state: %+v", got)
		}
		if first != nil && !reflect.DeepEqual(first, got) {
			t.Fatalf("order changed result: %+v vs %+v", first, got)
		}
		first = got
	}
}
