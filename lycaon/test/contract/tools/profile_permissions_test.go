package contract

import (
	"context"
	"maps"
	"path"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/sandbox"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Each profile sets its own permissions. A session that widens the allowlist
// must still apply its own explicit denials, even under open-world access.
func TestProfileDenialsAtNativeBoundary(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	manifest, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native tools", err)
	tools := manifest.NativeToolNames()
	ctx := t.Context()
	session := sandbox.WithSessionID(ctx, "expanded")
	exact, expanded, allowed := false, false, false
	for _, p := range profiles {
		if len(p.DenyTools) == 0 {
			continue
		}
		base := p
		base.DenyTools = nil
		boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{base})
		overlay := p
		overlay.Tools = maps.Clone(p.Tools)
		overlay.Tools["*"] = true
		boundary.SetProfileSource(func(_ context.Context, sid string) ([]sandbox.ToolProfile, error) {
			if sid == "expanded" {
				return []sandbox.ToolProfile{overlay}, nil
			}
			return nil, nil
		})
		for _, name := range tools {
			denied := false
			for _, pattern := range p.DenyTools {
				match, err := path.Match(pattern, name)
				contractcheck.FailErr(t, "match deny pattern", err)
				if match {
					denied = true
					exact = exact || pattern == name
					expanded = expanded || pattern != name
				}
			}
			allowed = allowed || !denied
			if p.ToolDenied(name) != denied || p.ToolAllowed(name) != (!denied && base.ToolAllowed(name)) {
				t.Fatalf("%s/%s mismatched profile denial: want denied=%t", p.ID, name, denied)
			}
			for _, access := range []sandbox.ToolAccess{sandbox.ToolAccessProfile, sandbox.ToolAccessAll} {
				if err := boundary.AssertToolAllowed(session, p.ID, name, access); (err != nil) != denied {
					t.Fatalf("session %s/%s/%s denied=%t: %v", p.ID, name, access, denied, err)
				}
			}
			if err := boundary.AssertToolAllowed(ctx, p.ID, name, sandbox.ToolAccessAll); err != nil {
				t.Fatalf("session denial escaped into base profile %s/%s: %v", p.ID, name, err)
			}
		}
	}
	if !exact || !expanded || !allowed {
		t.Fatalf("native catalog coverage: exact=%t wildcard=%t allowed=%t", exact, expanded, allowed)
	}
}
