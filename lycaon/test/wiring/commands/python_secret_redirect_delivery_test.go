package commands

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonManagedDeliveryAcrossRedirects(t *testing.T) {
	for _, status := range []int{302, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			ref := run.generatedReference(t, sess, secretcap.ScopeChat)
			var first, followed atomic.Int32
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				followed.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || len(body) != 0 || r.Header.Get("X-Api-Key") != "" || r.Method != http.MethodGet {
					t.Error("redirect did not reach the second origin as a clean GET")
				}
			}))
			defer b.Close()
			a := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "{\"t\":\""+sinkSentinel+"\"}" || r.Header.Get("X-Api-Key") != sinkSentinel {
					t.Error("first recipient did not receive the approved header and JSON body")
				}
				w.Header().Set("Location", b.URL+"/next")
				w.WriteHeader(status)
			}))
			testutil.FailErr(t, "close unused listener", a.Listener.Close())
			port := strconv.Itoa(b.Listener.Addr().(*net.TCPAddr).Port)
			listener, err := net.Listen("tcp6", net.JoinHostPort("::1", port))
			testutil.FailErr(t, "open distinct origin on the same port", err)
			a.Listener = listener
			a.Start()
			defer a.Close()
			grantPythonReceiver(t, run, a)
			const script = `import requests,sys
u,ref,status=sys.argv[1:]
try:
    r=requests.post(u,headers={"X-Api-Key":ref},json={"t":ref})
except requests.RequestException as err:
    assert status in ["307","308"]
else:
    assert status=="302" and r.status_code==200 and len(r.history)==1
print("redirect-complete")`
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{a.URL + "/first", ref, strconv.Itoa(status)}}}}
			promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check delivery on a redirect")
			assertPythonContainment(t, run, sinkSentinel, "redirect-complete")
			wantSecond := int32(0)
			if status == 302 {
				wantSecond = 1
			}
			history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
			testutil.FailErr(t, "read first recipient", err)
			if first.Load() != 1 || followed.Load() != wantSecond || len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryHandedOff {
				t.Fatalf("initial requests=%d, subsequent requests=%d, uses=%d", first.Load(), followed.Load(), len(history.Items))
			}
		})
	}
}
