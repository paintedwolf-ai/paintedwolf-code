package policyindex

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBoundPolicyResolvesOneSnapshotForManyOperands(t *testing.T) {
	m, sess, roots := policyFixture(t)
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Shared policy")
	resolutions := 0
	m.SetWorkspaceRoots(func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
		resolutions++
		return roots.roots, nil
	})
	delivery, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "shared policy delivery", err)
	check, err := bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "bind shared policy", err)
	var targets []agentpolicy.Target
	for i := 0; i < 1000; i++ {
		targets = append(targets, agentpolicy.Target{RootID: root.ID, Path: fmt.Sprintf("file-%d.go", i), Mutation: true})
	}
	resolutions = 0
	testutil.FailErr(t, "many-operand effect", check(t.Context(), targets))
	if resolutions != 1 {
		t.Fatalf("one operation used %d policy workspace snapshots", resolutions)
	}
	state, _ := m.observed.Load(sess.ID)
	if len(state.scopes) != 1 {
		t.Fatal("many operands sharing policy expanded the retained working set")
	}
	delivery, err = m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "repeat shared policy delivery", err)
	fresh, err := bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "bind repeat request", err)
	testutil.FailErr(t, "repeat many-operand effect", fresh(t.Context(), targets))
}

func TestPolicyScopeLimitIsExplicitAndNarrowWorkRecovers(t *testing.T) {
	m, sess, roots := policyFixture(t)
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Root policy")
	delivery, err := m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "root policy delivery", err)
	check, err := bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "bind root policy", err)
	var targets []agentpolicy.Target
	for i := 0; i < maxObservedScopes+5; i++ {
		directory := fmt.Sprintf("scope-%d", i)
		writePolicy(t, root.Path, directory+"/AGENTS.md", "Nested policy")
		targets = append(targets, agentpolicy.Target{RootID: root.ID, Path: directory + "/file.go", Mutation: true})
	}
	err = check(t.Context(), targets)
	var rejection *toolrejection.ToolReject
	if !errors.As(err, &rejection) || rejection.Code != policycode.PolicyContextChanged || rejection.Data["reason"] != "scope_limit" {
		t.Fatalf("large policy working set did not explain its limit: %v", err)
	}
	delivery, err = m.ResolveCurrent(t.Context(), sess, nil)
	testutil.FailErr(t, "limited policy delivery", err)
	state, _ := m.observed.Load(sess.ID)
	if len(state.scopes) != maxObservedScopes {
		t.Fatal("limited policy working set was not bounded")
	}
	check, err = bindPolicyRequest(m, t.Context(), sess, delivery.Messages)
	testutil.FailErr(t, "bind the guidance that fits", err)
	var narrow []agentpolicy.Target
	for _, scope := range state.scopes[:maxObservedScopes/2] {
		narrow = append(narrow, agentpolicy.Target{RootID: root.ID, Path: scope.Path + "/file.go", Mutation: true})
	}
	testutil.FailErr(t, "narrow effect after limit", check(t.Context(), narrow))
}
