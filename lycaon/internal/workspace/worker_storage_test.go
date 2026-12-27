//go:build darwin || linux

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerRootsSeparateDataFromDrafts(t *testing.T) {
	wider := t.TempDir()
	state := filepath.Join(wider, "host")
	t.Setenv(configdir.EnvConfigDir, state)
	data := filepath.Join(state, "projects", "sample")
	child := filepath.Join(data, "tool-output")
	alias := filepath.Join(wider, "alias")
	draft := enginepaths.DraftWorkspaceUnder(state, "sample")
	for _, dir := range []string{child, draft} {
		testutil.FailErr(t, "create root", os.MkdirAll(dir, 0700))
	}
	testutil.FailErr(t, "link to data", os.Symlink(data, alias))
	mgr := recoveryManagerAt(t, state)
	t.Cleanup(mgr.CloseRecovery)
	for _, tc := range []struct {
		name, dir string
		refuse    bool
	}{
		{"project", data, true}, {"child", child, true}, {"link", alias, true}, {"draft", draft, false}, {"wider", wider, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, err := mgr.CreateWorkerWorkspace(t.Context(), tc.dir, "job-"+tc.name)
			if tc.refuse {
				if binding != nil || !errors.Is(err, layeredfs.ErrInvalidRoot) {
					t.Fatalf("binding=%+v err=%v", binding, err)
				}
				return
			}
			testutil.FailErr(t, "prepare working folder", err)
			testutil.FailErr(t, "release working folder", mgr.DestroyWorkerWorkspace(t.Context(), binding))
		})
	}
}
