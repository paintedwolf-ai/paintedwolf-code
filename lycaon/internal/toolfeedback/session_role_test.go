package toolfeedback

import (
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// The session role follows the session's identity and parent link alone:
// posture and mode, set or not, never make a session a coordinator.
func TestOccurrenceSessionRoleFollowsIdentityAndParent(t *testing.T) {
	for _, id := range []string{"", "session"} {
		for _, parent := range []string{"", "parent"} {
			for _, posture := range []string{"", "build"} {
				for _, mode := range []string{"", "auto"} {
					ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: id, ParentSessionID: parent, Posture: posture, Mode: mode})
					gc := oar.NewGuardContext()
					fillOccurrenceIdentity(ctx, gc)
					want := ""
					switch {
					case parent != "":
						want = oar.SessionRoleWorker
					case id != "":
						want = oar.SessionRoleCoordinator
					}
					if gc.SessionRole() != want {
						t.Fatalf("id=%q parent=%q posture=%q mode=%q: role %q, want %q", id, parent, posture, mode, gc.SessionRole(), want)
					}
				}
			}
		}
	}
}

// BlockPlane publishes paintedwolf.session_role through the typed
// binding from the real curationctx session parent link into compiled rules.
func TestBlockPlanePublishesSessionRoleThroughCompiledRules(t *testing.T) {
	rs := oar.NewRuleSet([]*oar.Rule{
		{
			ID:          "BP_COORDINATOR_ROLE",
			Kind:        oar.KindPolicy,
			Anchor:      oar.AnchorToolPreInvoke,
			When:        `paintedwolf.session_role == "coordinator"`,
			Effect:      oarcore.EffectBlock,
			Enforcement: "enforce",
		},
		{
			ID:          "BP_WORKER_ROLE",
			Kind:        oar.KindPolicy,
			Anchor:      oar.AnchorToolPreInvoke,
			When:        `paintedwolf.session_role == "worker"`,
			Effect:      oarcore.EffectBlock,
			Enforcement: "enforce",
		},
	})
	pipe := oar.NewGuardPipeline(rs, nil, oar.NewCounterStore())
	pipe.EnableAnchor(oar.AnchorToolPreInvoke)
	bp := &BlockPlane{Pipeline: pipe}

	cases := []struct {
		name     string
		sess     curationctx.Session
		wantRule string
	}{
		{
			name:     "coordinator_root_session",
			sess:     curationctx.Session{SessionID: "root-1", ParentSessionID: "", Posture: "build", Mode: "auto", Surface: "worker"},
			wantRule: "BP_COORDINATOR_ROLE",
		},
		{
			name:     "worker_child_session",
			sess:     curationctx.Session{SessionID: "child-1", ParentSessionID: "root-1", Posture: "build", Mode: "auto", Surface: "coordinator"},
			wantRule: "BP_WORKER_ROLE",
		},
		{
			name:     "swapped_parent_only",
			sess:     curationctx.Session{SessionID: "", ParentSessionID: "root-1", Posture: "build", Mode: "auto"},
			wantRule: "BP_WORKER_ROLE",
		},
		{
			name:     "unscoped_with_posture_and_mode",
			sess:     curationctx.Session{SessionID: "", ParentSessionID: "", Posture: "build", Mode: "auto", Surface: "coordinator"},
			wantRule: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := curationctx.WithSession(t.Context(), tc.sess)
			decision, err := bp.evaluateBlock(ctx, oar.AnchorToolPreInvoke, "read", "default", nil, nil)
			if err != nil {
				t.Fatalf("evaluate pre-invocation rule: %v", err)
			}
			if tc.wantRule == "" {
				if decision != nil {
					t.Fatalf("unscoped occurrence triggered %+v", decision)
				}
				return
			}
			if decision == nil || decision.Rule != tc.wantRule || decision.Effect != oarcore.EffectBlock {
				t.Fatalf("decision = %+v, want block by %q", decision, tc.wantRule)
			}
		})
	}
}
