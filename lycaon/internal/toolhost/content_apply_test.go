package toolhost_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

type undecided struct{ hitl.CheckpointManager }

type workflowPaths []string

func (p workflowPaths) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	if p == nil {
		return "", nil, nil
	}
	return "Release", &workflowdef.PhaseContentReview{Paths: p}, nil
}

// A project's path pattern covers the same files wherever the project writes it.
func TestReviewPatternsCoverTheSamePathsInEveryRule(t *testing.T) {
	root := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	testutil.FailErr(t, "link the project folder", os.Symlink(root, linked))
	askers := map[string]func(pattern string) *toolhost.ContentApplyService{
		"review rule": func(pattern string) *toolhost.ContentApplyService {
			review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
			testutil.FailErr(t, "create review rules", err)
			testutil.FailErr(t, "store review rule", review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: pattern}}}))
			return &toolhost.ContentApplyService{Mgr: undecided{}, Review: review}
		},
		"workflow": func(pattern string) *toolhost.ContentApplyService {
			review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
			testutil.FailErr(t, "create review rules", err)
			return &toolhost.ContentApplyService{Mgr: undecided{}, Review: review, Workflow: workflowPaths{pattern}}
		},
	}
	tctx := tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "root", Label: "main", Path: root, IsPrimary: true}}, ActiveRootID: "root",
	}}
	for _, tc := range []struct {
		pattern, path string
		covers        bool
	}{
		{"**", "src/deep/main.go", true},
		{"*", "src/deep/main.go", true},
		{".", "src/deep/main.go", true},
		{"src", "src/deep/main.go", true},
		{"./src/", "src/deep/main.go", true},
		{"docs/../src", "src/deep/main.go", true},
		{"src", "srcs/main.go", false},
		{"src/**", "src/deep/main.go", true},
		{"src/**", "docs/main.go", false},
		{"src/**/*.go", "src/deep/main.go", true},
		{"src/**/*.go", "src/main.go", true},
		{"src/**/*.go", "src/deep/main.md", false},
		{"src/*.go", "src/deep/main.go", false},
		{"**/*.go", "main.go", true},
		{"*.pem", "certs/server/key.pem", true},
		{"*.pem", "certs/server/key.pem.txt", false},
		{"Makefile", "tools/Makefile", true},
		{"tools/Makefile", "Makefile", false},
		{root, "src/main.go", true},
		{root + "/src/**", "src/deep/main.go", true},
		{root + "/src/**", "docs/main.go", false},
		{linked + "/src/*.go", "src/main.go", true},
		{filepath.Dir(root) + "/elsewhere", "src/main.go", false},
		{"../elsewhere/**", "src/main.go", false},
		{"@main/src/**", "src/main.go", true},
		{"@other/src/**", "src/main.go", false},
	} {
		for name, asker := range askers {
			t.Run(name+"/"+tc.pattern+"/"+tc.path, func(t *testing.T) {
				resolved := projectpaths.Resolved{Abs: filepath.Join(root, tc.path), DisplayPath: tc.path}
				need, err := asker(tc.pattern).RequiresReview(t.Context(), "write", resolved, tctx)
				testutil.FailErr(t, "decide review", err)
				if need.Required != tc.covers {
					t.Fatalf("a change to %s asks = %v, want %v", tc.path, need.Required, tc.covers)
				}
			})
		}
	}
}
