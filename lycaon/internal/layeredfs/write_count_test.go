package layeredfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A reader that took a file before tells by the count alone whether it has to read it again.
func TestEveryContentChangeIsCountedAndNoOther(t *testing.T) {
	dir := t.TempDir()
	trunk, backing := filepath.Join(dir, "trunk"), filepath.Join(dir, "backing")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "make folder", os.Mkdir(d, 0o755))
	}
	core, err := New(Config{ViewID: "view", BackingDir: backing, Roots: []RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}}})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	at := QualifiedPath{RootID: "primary", Rel: "file"}
	_, err = core.WriteFile(at, []byte("one"), 0o644)
	testutil.FailErr(t, "write file", err)
	when, size := time.Unix(1, 0), int64(2)
	count := func() uint64 {
		t.Helper()
		changes, err := core.EnumerateChanges(false)
		testutil.FailErr(t, "list changes", err)
		if len(changes) != 1 {
			t.Fatalf("changes %+v", changes)
		}
		return changes[0].Writes
	}
	for _, step := range []struct {
		name   string
		do     func() error
		counts bool
	}{
		{"the same size", func() error { _, err := core.WriteFile(at, []byte("two"), 0o644); return err }, true},
		{"only the time", func() error { _, err := core.SetAttr(at, SetAttrRequest{MTime: &when}); return err }, false},
		{"a new size", func() error { _, err := core.SetAttr(at, SetAttrRequest{Size: &size}); return err }, true},
	} {
		before := count()
		testutil.FailErr(t, step.name, step.do())
		if after := count(); (after != before) != step.counts {
			t.Errorf("%s: count went from %d to %d", step.name, before, after)
		}
	}
}
