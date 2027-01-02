package browser

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A page gets a project file only where the current call may read it, also
// after the page was opened by an earlier call.
func TestAPageGetsOnlyAdmittedProjectFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, name := range []string{"index.html", "closed.js"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte("text of "+name), 0o600))
	}
	m := &CaptureFetch{Root: root, routes: newRouteTable(nil)}
	status := func(name string) int {
		return m.decide(http.MethodGet, StaticOrigin+"/"+name).status
	}
	refuse := func(closed string) AdmitFile {
		return func(path string) error {
			if filepath.Base(path) == closed {
				return errors.New("closed")
			}
			return nil
		}
	}
	for _, tc := range []struct {
		admit       AdmitFile
		page, asset int
	}{
		{nil, http.StatusOK, http.StatusOK},
		{refuse("closed.js"), http.StatusOK, http.StatusForbidden},
		{refuse("index.html"), http.StatusForbidden, http.StatusOK},
	} {
		m.SetAdmitFile(tc.admit)
		if page, asset := status("index.html"), status("closed.js"); page != tc.page || asset != tc.asset {
			t.Errorf("page %d, asset %d; want %d, %d", page, asset, tc.page, tc.asset)
		}
	}
}
