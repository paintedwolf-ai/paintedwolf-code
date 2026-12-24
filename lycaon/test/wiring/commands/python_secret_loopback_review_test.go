package commands

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonOnceReviewsRepeatedManagedLoopback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		plain     int32
		protected int32
		want      loopbackReviewCounts
	}{
		{"three protected requests", 0, 3, loopbackReviewCounts{compound: 1, secret: 2}},
		{"ordinary then protected", 1, 1, loopbackReviewCounts{port: 1, firstHost: 1, secret: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			testutil.FailErr(t, "ask about local services", run.h.Server.Admin.Settings.Service.Approvals.UpdateGlobal(testutil.SetTo(settings.ApprovalConfig{Posture: gate.PostureStrict})))
			ref := run.generatedReference(t, sess, secretcap.ScopeProject)
			var ordinary, protected, bad atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get("X-Api-Key") {
				case "":
					ordinary.Add(1)
				case sinkSentinel:
					protected.Add(1)
				default:
					bad.Add(1)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			script := fmt.Sprintf("import requests\nurl=%q\nfor _ in range(%d): assert requests.get(url).status_code==204\nfor _ in range(%d): assert requests.get(url,headers={'X-Api-Key':%q}).status_code==204\nprint('complete')", server.URL, tc.plain, tc.protected, ref)
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script}}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}
			var reviews loopbackReviewCounts
			port := server.Listener.Addr().(*net.TCPAddr).Port
			promptReviewingCards(t, session, "review these local requests", func(_ int, card wire.CheckpointEvent) string {
				return reviews.approve(t, card, port)
			})
			out := lastPythonResponse(t, run)
			var stop string
			if out.Stop != nil {
				stop = out.Stop.Code.String()
			}
			if reviews != tc.want || !out.CleanCompletion || strings.TrimSpace(out.Stdout) != "complete" || ordinary.Load() != tc.plain || protected.Load() != tc.protected || bad.Load() != 0 {
				t.Fatalf("reviews=%+v expected=%+v ordinary=%d protected=%d invalid=%d stop=%s", reviews, tc.want, ordinary.Load(), protected.Load(), bad.Load(), stop)
			}
			history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
			testutil.FailErr(t, "read reviewed releases", err)
			if len(history.Items) != int(tc.protected) {
				t.Fatalf("history rows=%d, deliveries=%d", len(history.Items), tc.protected)
			}
			for _, use := range history.Items {
				if use.Outcome != secretcap.UseResolved || use.Delivery != secretcap.DeliveryHandedOff || len(use.Recipients) != 1 || use.Recipients[0].Label != server.URL {
					t.Fatal("history did not record the reviewed recipient for a delivered request")
				}
			}
			t.Logf("ordinary=%d protected=%d port=%d first_host=%d compound=%d secret=%d history=%d", ordinary.Load(), protected.Load(), reviews.port, reviews.firstHost, reviews.compound, reviews.secret, len(history.Items))
		})
	}
}

type loopbackReviewCounts struct {
	port, firstHost, compound, secret int
}

func (reviews *loopbackReviewCounts) approve(t *testing.T, card wire.CheckpointEvent, port int) string {
	t.Helper()
	plan := card.ToolApproval.Plan
	hasPort, hasSecret := false, false
	for _, target := range plan.Subject.Targets {
		if target.Kind == wire.ApprovalTargetKindLocalPort {
			if fmt.Sprint(target.Details["port"]) != fmt.Sprint(port) {
				t.Fatal("card did not identify the exact local port")
			}
			hasPort = true
		}
		hasSecret = hasSecret || target.Kind == "secret"
	}
	if hasPort {
		if hasSecret {
			reviews.compound++
		} else {
			reviews.port++
		}
		return "approve_local_port_once"
	}
	if plan.Presentation.Gate == wire.GateFirstHost && plan.Presentation.Tool == "python" && plan.Presentation.Command == "Python HTTP GET" {
		reviews.firstHost++
		return "approve_current_action"
	}
	for _, option := range plan.Options {
		if option.ID == "send_unchanged" {
			reviews.secret++
			return option.ID
		}
	}
	t.Fatalf("unexpected local request review gate %s", plan.Presentation.Gate)
	return ""
}
