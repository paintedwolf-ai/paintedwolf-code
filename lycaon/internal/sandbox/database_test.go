package sandbox_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
)

func TestDatabaseAuthorityRequiresBothLiveAndFrozenProfiles(t *testing.T) {
	base := sandbox.ToolProfile{ID: "agent", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	read, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read effects", err)
	for _, tc := range []struct {
		name        string
		change      func(*sandbox.ToolProfile)
		sql, python bool
	}{
		{"no change", func(*sandbox.ToolProfile) {}, true, true},
		{"ordinary project write restriction", func(p *sandbox.ToolProfile) { p.WriteGlobs = []string{"docs/**"} }, true, true},
		{"read overlay", func(p *sandbox.ToolProfile) { p.ReadGlobs = []string{"work/{job}/**"} }, false, false},
		{"read-only effects", func(p *sandbox.ToolProfile) { p.CommandEffects = read }, false, false},
		{"command excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"command"} }, false, false},
		{"sql excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"sqlite3"} }, false, false},
		{"python excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"python"} }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			narrow := base
			tc.change(&narrow)
			b := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{base})
			var current sandbox.ToolProfile
			lookups := 0
			b.SetProfileSource(func(_ context.Context, session string) []sandbox.ToolProfile {
				lookups++
				if session != "worker" {
					t.Fatalf("overlay lookup for %q", session)
				}
				return []sandbox.ToolProfile{current}
			})
			ctx := sandbox.WithScopeTokens(sandbox.WithSessionID(t.Context(), "worker"), sandbox.ScopeTokens{Job: "job"})
			for _, pair := range [][2]sandbox.ToolProfile{{base, narrow}, {narrow, base}} {
				current = pair[0]
				frozen, _, err := toolprofiles.NewProfilePolicyEngine(b).FreezeCommandProfile(ctx, base.ID)
				testutil.FailErr(t, "freeze profile", err)
				current = pair[1]
				lookups = 0
				key, visible, writable := b.DatabaseAuthority(frozen, "worker", base.ID)
				python := b.DatabasePythonAllowed(frozen, "worker", base.ID)
				if lookups != 2 || visible != tc.sql || writable != tc.sql || (key != "") != tc.sql || python != tc.python {
					t.Errorf("frozen %+v then live %+v, read=%v write=%v python=%v lookups=%d", pair[0], pair[1], visible, writable, python, lookups)
				}
			}
		})
	}
}
