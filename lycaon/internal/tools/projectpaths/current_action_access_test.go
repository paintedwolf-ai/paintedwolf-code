package projectpaths_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type mutationRecorder struct{ paths []string }

func (r *mutationRecorder) RecordPrimaryMutation(_ context.Context, _, _ string, path string) {
	r.paths = append(r.paths, path)
}

func TestApprovedExternalWriteDoesNotRecordAProjectRewindPath(t *testing.T) {
	project := t.TempDir()
	outside := filepath.Join(filepath.VolumeName(project)+string(filepath.Separator), "unattached", t.Name())
	target := filepath.Join(outside, "notes.txt")
	recorder := &mutationRecorder{}
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID:     "root",
			MutationRecorder: recorder},
		Files: tools.InvocationFiles{ApprovedFileAccess: []pathgrant.Path{{Path: pathgrant.Canonical(target), Access: pathgrant.AccessWrite}}},
	}
	_, err := projectpaths.ResolveWrite(t.Context(), nil, tc, target)
	testutil.FailErr(t, "resolve external write", err)
	if len(recorder.paths) != 0 {
		t.Fatalf("external write recorded primary paths: %v", recorder.paths)
	}
	_, err = projectpaths.ResolveWrite(t.Context(), nil, tc, "notes.txt")
	testutil.FailErr(t, "resolve project write", err)
	if len(recorder.paths) != 1 || recorder.paths[0] != "notes.txt" {
		t.Fatalf("project write not recorded: %v", recorder.paths)
	}
}

func TestCurrentActionFileAccessIsExactAndDirectional(t *testing.T) {
	project := t.TempDir()
	outside := filepath.Join(filepath.VolumeName(project)+string(filepath.Separator), "unattached", t.Name())
	target := filepath.Join(outside, "notes.txt")
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID: "root"},
		Files: tools.InvocationFiles{ApprovedFileAccess: []pathgrant.Path{{Path: pathgrant.Canonical(target), Access: pathgrant.AccessRead}}},
	}
	_, err := projectpaths.ResolveRead(t.Context(), nil, tc, target)
	testutil.FailErr(t, "read approved path", err)
	if _, err := projectpaths.ResolveWrite(t.Context(), nil, tc, target); err == nil {
		t.Fatal("read approval authorized a write")
	}
	for _, path := range []string{outside, filepath.Join(target, "child"), filepath.Join(outside, "sibling")} {
		if _, err := projectpaths.ResolveRead(t.Context(), nil, tc, path); err == nil {
			t.Fatalf("exact approval authorized %q", path)
		}
	}
}

func TestCurrentActionFileAccessRejectsRetargetedSymlink(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	alias := filepath.Join(outside, "alias")
	first := filepath.Join(filepath.VolumeName(project)+string(filepath.Separator), "unattached", t.Name(), "first")
	second := filepath.Join(filepath.Dir(first), "second")
	testutil.FailErr(t, "create reviewed alias", os.Symlink(first, alias))
	target := filepath.Join(alias, "notes.txt")
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID: "root"},
		Files: tools.InvocationFiles{ApprovedFileAccess: []pathgrant.Path{{Path: pathgrant.Canonical(target), Access: pathgrant.AccessWrite}}},
	}
	testutil.FailErr(t, "remove reviewed alias", os.Remove(alias))
	testutil.FailErr(t, "retarget alias", os.Symlink(second, alias))
	if _, err := projectpaths.ResolveWrite(t.Context(), nil, tc, target); err == nil {
		t.Fatal("approval followed a changed symlink")
	}
}

// A reviewed Git path names an entry of the write root. A refused one is
// neither checked nor recorded, and an entry below a file stands for that file.
func TestReviewedEntryStaysInTheWriteRoot(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "create folders", errors.Join(
		os.MkdirAll(filepath.Join(project, ".git"), 0o755),
		os.Mkdir(filepath.Join(project, ".paintedwolf"), 0o755),
		os.WriteFile(filepath.Join(project, "note"), nil, 0o600),
		os.WriteFile(filepath.Join(outside, "secret"), nil, 0o600),
		os.Symlink(outside, filepath.Join(project, "away")),
		os.Symlink(filepath.Join(outside, "secret"), filepath.Join(project, "leaf"))))
	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, nil)
	for _, tc := range []struct {
		path    string
		blocked bool
		code    policycode.Code
		subject string
	}{
		{path: "note", subject: "note"},
		{path: "leaf", subject: "leaf"},
		{path: "note/old/file.txt", blocked: true, subject: "note"},
		{path: "note/old/file.txt"},
		{path: "leaf/old/file.txt", blocked: true},
		{path: "../secret", code: policycode.SurveyPathEscape},
		{path: ".", code: policycode.SurveyPathEscape},
		{path: "away/new.txt", code: policycode.SurveyPathEscape},
		{path: ".git/config", code: policycode.GitInternalsWriteDenied},
		{path: ".paintedwolf/recovery", blocked: true, code: policycode.GitInternalsWriteDenied},
	} {
		recorder := &mutationRecorder{}
		var checked []string
		got, err := projectpaths.ResolveWriteRootRelative(t.Context(), boundary, tools.ToolContext{Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}, ActiveRootID: "root", MutationRecorder: recorder,
		}}, tc.path, projectpaths.BlockedParent{Allow: tc.blocked}, func(r projectpaths.Resolved) error { checked = append(checked, r.ScopeRel); return nil })
		if tc.subject == "" {
			var reject *toolrejection.ToolReject
			if err == nil || errors.As(err, &reject) && reject.Code != tc.code || len(checked)+len(recorder.paths) != 0 {
				t.Errorf("%s: %v, want %s; checked %v, recorded %v", tc.path, err, tc.code, checked, recorder.paths)
			}
			continue
		}
		want := []string{tc.subject}
		if err != nil || got.ScopeRel != tc.path || !slices.Equal(checked, want) || !slices.Equal(recorder.paths, want) {
			t.Errorf("%s: %v, entry %q; checked %v, recorded %v, want %v", tc.path, err, got.ScopeRel, checked, recorder.paths, want)
		}
	}
}
