package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/oar"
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

// BlockPlane.Evaluate publishes paintedwolf.session_role through the typed
// binding from the real curationctx session parent link into compiled rules.
func TestBlockPlanePublishesSessionRoleThroughCompiledRules(t *testing.T) {
	rs, err := oar.CompileRuleSet([]*oar.Rule{
		{
			ID:          "BP_SESSION_ROLE_COORD",
			Anchor:      oar.AnchorToolPreInvoke,
			When:        `paintedwolf.session_role == "coordinator"`,
			Effect:      "block",
			Code:        "BP_COORDINATOR_ROLE",
			Enforcement: "enforce",
			Priority:    100,
		},
		{
			ID:          "BP_SESSION_ROLE_WORKER",
			Anchor:      oar.AnchorToolPreInvoke,
			When:        `paintedwolf.session_role == "worker"`,
			Effect:      "block",
			Code:        "BP_WORKER_ROLE",
			Enforcement: "enforce",
			Priority:    100,
		},
	})
	if err != nil {
		t.Fatalf("CompileRuleSet: %v", err)
	}
	pipe := oar.NewGuardPipeline(rs, nil)
	pipe.EnableAnchor(oar.AnchorToolPreInvoke)
	bp := &BlockPlane{Pipeline: pipe}

	cases := []struct {
		name     string
		sess     curationctx.Session
		wantCode string
	}{
		{
			name:     "coordinator_root_session",
			sess:     curationctx.Session{SessionID: "root-1", ParentSessionID: "", Posture: "build", Mode: "auto", Surface: "worker"},
			wantCode: "BP_COORDINATOR_ROLE",
		},
		{
			name:     "worker_child_session",
			sess:     curationctx.Session{SessionID: "child-1", ParentSessionID: "root-1", Posture: "build", Mode: "auto", Surface: "coordinator"},
			wantCode: "BP_WORKER_ROLE",
		},
		{
			name:     "swapped_parent_only",
			sess:     curationctx.Session{SessionID: "", ParentSessionID: "root-1", Posture: "build", Mode: "auto"},
			wantCode: "BP_WORKER_ROLE",
		},
		{
			name:     "unscoped_with_posture_and_mode",
			sess:     curationctx.Session{SessionID: "", ParentSessionID: "", Posture: "build", Mode: "auto", Surface: "coordinator"},
			wantCode: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := curationctx.WithSession(t.Context(), tc.sess)
			err := bp.Evaluate(ctx, oar.AnchorToolPreInvoke, "read", "default", nil, nil)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Evaluate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("Evaluate() = %v, want error containing %q", err, tc.wantCode)
			}
		})
	}
}
