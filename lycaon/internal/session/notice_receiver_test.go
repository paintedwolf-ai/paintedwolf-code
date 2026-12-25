package session_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host selects a notice by the session that receives it: a scan result is
// for the chat, a failed lock on stored credentials for everyone.
func TestHostSelectsNoticesByTheReceivingSession(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(st, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	guidance := mgr.Coordinator.Guidance
	testutil.FailErr(t, "install anchor registry", guidance.InstallAnchorRegistry())
	chat, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	worker, err := st.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)

	for _, tc := range []struct {
		id           anchor.ID
		chat, worker bool
	}{
		{anchor.ScanDelta, true, false},
		{anchor.AuthzSealFailed, true, true},
	} {
		for _, to := range []struct {
			name, session string
			want          bool
		}{{"chat", chat.ID, tc.chat}, {"worker", worker.ID, tc.worker}} {
			before := guidance.PendingIDs(t.Context(), to.session)
			guidance.Emit(t.Context(), to.session, tc.id, anchor.Envelope{})
			after := guidance.PendingIDs(t.Context(), to.session)
			if got := !slices.Equal(before, after); got != to.want {
				t.Errorf("%s to the %s: queued %t, want %t (%v)", tc.id, to.name, got, to.want, after)
			}
		}
	}
}
