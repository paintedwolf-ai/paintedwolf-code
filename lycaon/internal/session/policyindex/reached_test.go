package policyindex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// reachedFixture binds a request under the root policy and counts how often the
// session's folders are looked up, once for each policy resolution.
func reachedFixture(t *testing.T) (m *Service, sess *api.Session, root projectroot.RootRef, check tools.AgentPolicyCheck, resolutions *int) {
	t.Helper()
	m, sess, roots := policyFixture(t)
	root = roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Root policy")
	delivery, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "root policy delivery", err)
	check, err = bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "bind root policy", err)
	resolutions = new(int)
	m.SetWorkspaceRoots(func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
		*resolutions++
		return roots.roots, nil
	})
	return m, sess, root, check, resolutions
}

func readPaths(t *testing.T, check tools.AgentPolicyCheck, root projectroot.RootRef, paths ...string) {
	t.Helper()
	for _, path := range paths {
		testutil.FailErr(t, "read "+path, check(t.Context(), []agentpolicy.Target{{RootID: root.ID, Path: filepath.Join(root.Path, path)}}))
	}
}

func deliveredText(t *testing.T, m *Service, sess *api.Session) string {
	t.Helper()
	delivery, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "next request policy", err)
	var text strings.Builder
	for _, message := range delivery.Messages {
		text.WriteString(message.Content)
	}
	return text.String()
}

func TestReadsResolvePolicyOnceForTheNextRequest(t *testing.T) {
	m, sess, root, check, resolutions := reachedFixture(t)
	writePolicy(t, root.Path, "deep/AGENTS.md", "Deep policy")
	_, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "request without reads", err)
	baseline := *resolutions
	*resolutions = 0
	for i := range 500 {
		readPaths(t, check, root, "deep", fmt.Sprintf("deep/file-%d.go", i), fmt.Sprintf("plain-%d/file.go", i))
	}
	if *resolutions != 0 {
		t.Fatalf("1500 reads resolved policy %d times", *resolutions)
	}
	if text := deliveredText(t, m, sess); !strings.Contains(text, "Deep policy") {
		t.Fatalf("guidance of a folder that was read did not reach the next request:\n%s", text)
	}
	if *resolutions != baseline+1 {
		t.Fatalf("the request after 1500 reads resolved policy %d times, want %d and one batch", *resolutions, baseline)
	}
	*resolutions = 0
	if text := deliveredText(t, m, sess); !strings.Contains(text, "Deep policy") || *resolutions != baseline {
		t.Fatalf("a later request resolved %d times, want %d:\n%s", *resolutions, baseline, text)
	}
}

// The guidance that counts is what the folder holds when the request is built.
func TestPolicyChangedAfterAReadReachesTheNextRequest(t *testing.T) {
	m, sess, root, check, _ := reachedFixture(t)
	writePolicy(t, root.Path, "edited/AGENTS.md", "Before the edit")
	writePolicy(t, root.Path, "removed/AGENTS.md", "Removed policy")
	readPaths(t, check, root, "created/file.go", "edited/file.go", "removed/file.go")
	writePolicy(t, root.Path, "created/AGENTS.md", "Created policy")
	writePolicy(t, root.Path, "edited/AGENTS.md", "After the edit")
	testutil.FailErr(t, "remove policy", os.Remove(filepath.Join(root.Path, "removed/AGENTS.md")))
	text := deliveredText(t, m, sess)
	for want, present := range map[string]bool{"Created policy": true, "After the edit": true, "Before the edit": false, "Removed policy": false} {
		if strings.Contains(text, want) != present {
			t.Errorf("%q delivered = %v, want %v:\n%s", want, !present, present, text)
		}
	}
}

func TestMutationAfterReadsChecksPolicyAsItIsNow(t *testing.T) {
	m, sess, root, check, _ := reachedFixture(t)
	target := []agentpolicy.Target{{RootID: root.ID, Path: filepath.Join(root.Path, "work/file.go"), Mutation: true}}
	readPaths(t, check, root, "read/file.go", "work/file.go")
	testutil.FailErr(t, "mutation under delivered policy", check(t.Context(), target))
	writePolicy(t, root.Path, "read/AGENTS.md", "Read policy")
	readPaths(t, check, root, "read/file.go")
	writePolicy(t, root.Path, "work/AGENTS.md", "Work policy")
	policyReject(t, check(t.Context(), target), "POLICY_CONTEXT_CHANGED")
	text := deliveredText(t, m, sess)
	if !strings.Contains(text, "Work policy") || !strings.Contains(text, "Read policy") {
		t.Fatalf("a refused mutation lost guidance that was reached before it:\n%s", text)
	}
	state, _ := m.observed.Load(sess.ID)
	var order []string
	for _, scope := range state.scopes {
		order = append(order, scope.Path)
	}
	if !slices.Equal(order, []string{".", "work", "read"}) {
		t.Fatalf("retained folders = %v, want the mutation's before those only read", order)
	}
}

func TestReachedPathsSurviveACanceledRequest(t *testing.T) {
	m, sess, root, check, _ := reachedFixture(t)
	writePolicy(t, root.Path, "deep/AGENTS.md", "Deep policy")
	readPaths(t, check, root, "deep/file.go")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.settleReached(canceled, sess); err == nil {
		t.Fatal("a canceled request settled the reached paths")
	}
	if text := deliveredText(t, m, sess); !strings.Contains(text, "Deep policy") {
		t.Fatalf("a canceled request dropped guidance that was reached:\n%s", text)
	}
}
