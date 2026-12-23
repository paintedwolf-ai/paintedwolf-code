package tools

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
)

func TestHostNamesOnlyPathsBothPoliciesAllow(t *testing.T) {
	root := projectroot.RootRef{ID: "r1", Path: t.TempDir(), IsPrimary: true}
	tc := ToolContext{Source: InvocationSource{Roots: []projectroot.RootRef{root}, ActiveRootID: "r1"}}
	allowed := func(rel string, dir bool) bool {
		return tc.NameAuthority(t.Context())(t.Context(), filepath.Join(root.Path, rel), dir)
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
	if tc.NameAuthority(t.Context())(t.Context(), filepath.Join(t.TempDir(), "elsewhere"), false) {
		t.Fatal("a path no rule can be asked about was allowed")
	}
}
