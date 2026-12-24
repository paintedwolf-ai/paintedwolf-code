package tools

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestHostNamesOnlyPathsBothPoliciesAllow(t *testing.T) {
	root := projectroot.RootRef{ID: "r1", Path: t.TempDir(), IsPrimary: true}
	tc := ToolContext{Source: InvocationSource{Roots: []projectroot.RootRef{root}, ActiveRootID: "r1"}}
	allowed := func(rel string, dir bool) bool {
		got, err := tc.NameAuthority(t.Context())(t.Context(), filepath.Join(root.Path, rel), dir)
		testutil.FailErr(t, "ask about a path", err)
		return got
	}
	if !allowed("private", true) {
		t.Fatal("a path was withheld without a rule")
	}
	tc.Host.WithheldPaths = func(context.Context) PathWithheld {
		return func(at projectroot.RootRef, rel string, dir bool) bool {
			return at.ID == "r1" && rel == "private" && dir
		}
	}
	if allowed("private", true) || !allowed("private", false) || !allowed("public", true) {
		t.Fatal("the path rule was not asked about the path that would be named")
	}
	if got, err := tc.NameAuthority(t.Context())(t.Context(), filepath.Join(t.TempDir(), "elsewhere"), false); got || err != nil {
		t.Fatalf("a path outside every root: allowed %v, error %v", got, err)
	}
}

// A policy that could not be asked has not refused anything.
func TestAnUnansweredPolicyCheckIsNoRefusal(t *testing.T) {
	root := projectroot.RootRef{ID: "r1", Path: t.TempDir(), IsPrimary: true}
	tc := ToolContext{Source: InvocationSource{Roots: []projectroot.RootRef{root}, ActiveRootID: "r1"}}
	for _, row := range []struct {
		name              string
		answer            error
		allowed, answered bool
	}{
		{"allowed", nil, true, true},
		{"refused", &toolrejection.ToolReject{Code: policycode.PolicyContextChanged}, false, true},
		{"policy unavailable", &toolrejection.ToolReject{Code: policycode.PolicyContextUnavailable}, false, false},
		{"cut short", context.DeadlineExceeded, false, false},
		{"failed", errors.New("the policy could not be read"), false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error { return row.answer })
			allowed, err := tc.NameAuthority(t.Context())(ctx, filepath.Join(root.Path, "a.go"), false)
			if allowed != row.allowed || (err == nil) != row.answered {
				t.Fatalf("allowed %v, error %v", allowed, err)
			}
		})
	}
}
