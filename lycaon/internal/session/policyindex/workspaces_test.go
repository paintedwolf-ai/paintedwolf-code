package policyindex

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPolicyUsesTheInvokedWorkerWorkspaceForEverySurface(t *testing.T) {
	m, sess, roots := policyFixture(t)
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Project-tree policy")
	branch := t.TempDir()
	writePolicy(t, branch, "AGENTS.md", "Worker-branch policy")
	writePolicy(t, branch, "worker-only/AGENTS.md", "Worker nested policy")
	bound := append([]projectroot.RootRef(nil), roots.roots...)
	bound[0].Path = branch
	m.SetWorkspaceRoots(func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return bound, nil })
	warmIndex(m, sess)
	index := m.Index(t.Context(), sess, true)
	if !strings.Contains(index.Message.Content, "worker-only/AGENTS.md") || index.RootOnly {
		t.Fatal("policy index did not follow the execution workspace")
	}
	delivery, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "worker policy delivery", err)
	if len(delivery.Messages) != 1 || !strings.Contains(delivery.Messages[0].Content, "Worker-branch policy") || strings.Contains(delivery.Messages[0].Content, "Project-tree policy") {
		t.Fatal("worker policy delivery read another physical workspace")
	}
	check, err := bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "worker policy binding", err)
	testutil.FailErr(t, "worker root write", check(t.Context(), []agentpolicy.Target{{RootID: root.ID, Path: filepath.Join(branch, "new.go"), Mutation: true}}))
	policyReject(t, check(t.Context(), []agentpolicy.Target{{RootID: root.ID, Path: filepath.Join(branch, "worker-only/new.go"), Mutation: true}}), "POLICY_CONTEXT_CHANGED")
	chain, err := m.forPaths(t.Context(), sess, []string{"worker-only/new.go"})
	testutil.FailErr(t, "worker path policy", err)
	if !slices.ContainsFunc(chain, func(message api.Message) bool {
		return strings.Contains(message.Content, "Worker nested policy")
	}) {
		t.Fatal("path policy lookup did not follow worker workspace")
	}
	bound[0].Path = root.Path
	policyReject(t, check(t.Context(), []agentpolicy.Target{{RootID: root.ID, Path: filepath.Join(branch, "new.go"), Mutation: true}}), "POLICY_CONTEXT_UNAVAILABLE")
}

// A worker's files are written as its coordinator sees the project, and can lie
// where no project instructions are.
func TestPathPolicyFindsTheProjectFoldersAmongAWorkersFiles(t *testing.T) {
	m, sess, roots := policyFixture(t)
	first, second := roots.roots[0].Path, roots.roots[1].Path
	writePolicy(t, second, "nested/AGENTS.md", "Second policy")
	// The worker reads its own copy of the first folder.
	copied := t.TempDir()
	writePolicy(t, copied, "nested/AGENTS.md", "Nested policy")
	bound := append([]projectroot.RootRef(nil), roots.roots...)
	bound[0].Path = copied
	m.SetWorkspaceRoots(func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return bound, nil })
	testutil.FailErr(t, "link out", os.Symlink(t.TempDir(), filepath.Join(copied, "out")))
	for path, want := range map[string]string{
		"nested/new.go": "Nested policy", "nested/*.go": "Nested policy", "@app/nested/new.go": "Nested policy", "$app/nested/**": "Nested policy",
		filepath.Join(first, "nested/new.go"): "Nested policy", filepath.Join(first, "nested/*.go"): "Nested policy",
		"@library/nested/new.go": "Second policy", "${library}/nested/new.go": "Second policy", filepath.Join(second, "nested/new.go"): "Second policy",
		"nested/AGENTS.md/part": "Nested policy",
		"out/new.go":            string(StatusUnavailable),
		"$scratch/list.md":      "", "${scratch}/list.md": "", "@scratch": "", "$scratch/*.md": "", "$output/list.md": "",
		"absent/new.go": "", "../beside.go": "", "/": "", "@nowhere/new.go": "", filepath.Join(t.TempDir(), "new.go"): "",
	} {
		for _, paths := range [][]string{{path}, {path, "nested/other.go"}} {
			got, err := m.forPaths(t.Context(), sess, paths)
			testutil.FailErr(t, path, err)
			var text strings.Builder
			for _, message := range got {
				text.WriteString(message.Content)
			}
			if !strings.Contains(text.String(), want) || want == "" && len(paths) == 1 && len(got) != 0 {
				t.Errorf("%s brought %q, want %q", path, text.String(), want)
			}
			if len(paths) == 2 && !strings.Contains(text.String(), "Nested policy") {
				t.Errorf("%s hid the instructions of the project file beside it", path)
			}
		}
	}
}
