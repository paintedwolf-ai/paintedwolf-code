package survey

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func warmSurveyContent(t *testing.T, catalog *sourcecatalog.Catalog, root string, entries []sourcecatalog.Entry) bool {
	t.Helper()
	observable := true
	for _, entry := range entries {
		if entry.IsDir || entry.IsSymlink {
			continue
		}
		file, err := os.Open(filepath.Join(root, filepath.FromSlash(entry.Path)))
		testutil.FailErr(t, "open fixture content", err)
		info, err := file.Stat()
		testutil.FailErr(t, "stat fixture content", err)
		version := fspath.ObserveFile(info)
		observable = observable && version.Known && version.Links > 0
		observation := catalog.Literals.BeginRead(root, entry, version)
		_, err = io.Copy(io.Discard, observation.Wrap(t.Context(), file))
		testutil.FailErr(t, "observe fixture stream", err)
		testutil.FailErr(t, "close fixture stream", file.Close())
		observation.Commit()
		observation.Close()
	}
	return observable
}
