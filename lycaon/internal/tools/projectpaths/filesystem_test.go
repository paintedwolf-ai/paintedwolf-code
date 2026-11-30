package projectpaths_test

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestMachineTempUsesOrdinaryNativePathScope(t *testing.T) {
	project, temp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", temp)
	path := filepath.Join(temp, "input.txt")
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}, ActiveRootID: "root",
	}}
	_, err := projectpaths.ResolveRead(t.Context(), nil, tc, path)
	requireReject(t, err, "SURVEY_PATH_ESCAPE")
	_, err = projectpaths.ResolveWrite(t.Context(), nil, tc, path)
	requireReject(t, err, "SURVEY_PATH_ESCAPE")
}

func TestReviewedNativeWriteCreatesAnAbsentCacheRoot(t *testing.T) {
	project := t.TempDir()
	cache := filepath.Join(t.TempDir(), "new-cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "package", "manifest.txt")
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, nil)
	_, err := projectpaths.ResolveWrite(t.Context(), boundary, tc, path)
	requireReject(t, err, "SURVEY_PATH_ESCAPE")
	tc.Files.GrantedWriteRoots = []string{cache}
	resolved, err := projectpaths.ResolveWrite(t.Context(), boundary, tc, path)
	testutil.FailErr(t, "resolve absent cache file", err)
	_, err = fseffect.Replace(fseffect.ReplaceRequest{Location: resolved.EffectLocation(), Source: strings.NewReader("ready"), Mode: 0o600})
	testutil.FailErr(t, "create cache file", err)
	file, err := fseffect.OpenRead(resolved.EffectLocation())
	testutil.FailErr(t, "open cache file", err)
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	testutil.FailErr(t, "read cache file", err)
	if string(data) != "ready" || !resolved.External {
		t.Fatalf("cache write changed data or project identity: %q, %+v", data, resolved)
	}
}
