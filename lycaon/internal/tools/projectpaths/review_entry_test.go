package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// The Git index can hold an entry whose folder has become a file. It keeps its
// place, and the limits of that file decide about it.
func TestReviewEntryBelowFile(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write files", errors.Join(
		os.WriteFile(filepath.Join(root, "sub"), nil, 0o600),
		os.WriteFile(filepath.Join(outside, "file"), nil, 0o600),
		os.Symlink(filepath.Join(outside, "file"), filepath.Join(root, "away")),
	))
	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: toolprofiles.DefaultToolProfileID, ReadGlobs: []string{"**"},
	}})
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root",
	}}
	for path, code := range map[string]policycode.Code{
		"sub/b.txt":       {},
		"sub/deep/b.txt":  {},
		"away/b.txt":      policycode.SurveyPathEscape,
		"sub/.git/config": policycode.GitInternalsWriteDenied,
		"away/deep/b.txt": policycode.SurveyPathEscape,
	} {
		entry, err := projectpaths.ResolveReviewEntry(t.Context(), boundary, tc, path)
		if code.IsZero() {
			if err != nil || entry.ScopeRel != path {
				t.Errorf("%s: %v, entry %q", path, err, entry.ScopeRel)
			}
			continue
		}
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != code {
			t.Errorf("%s: %v, want %s", path, err, code)
		}
	}
}
