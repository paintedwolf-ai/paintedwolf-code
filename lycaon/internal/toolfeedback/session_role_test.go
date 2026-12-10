package toolfeedback

import (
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
					if gc.Session.Role != want {
						t.Fatalf("id=%q parent=%q posture=%q mode=%q: role %q, want %q", id, parent, posture, mode, gc.Session.Role, want)
					}
				}
			}
		}
	}
}
