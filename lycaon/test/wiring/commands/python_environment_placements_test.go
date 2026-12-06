package commands

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonEnvironmentReferenceInHeaderAndForm(t *testing.T) {
	var headers, forms atomic.Int32
	var fixture *secretSinkRun
	result, _ := runWithCreatedSecret(t, "Grafana password", "GRAFANA_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, _ string, run *secretSinkRun) []wiring.CitableStep {
		fixture = run
		requirePythonSecretGuest(t, run)
		recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/header":
				if r.Method == http.MethodGet && r.Header.Get("X-Api-Key") == sinkSentinel {
					headers.Add(1)
				}
			case "/form":
				if r.Method == http.MethodPost && r.PostFormValue("token") == sinkSentinel {
					forms.Add(1)
				}
			default:
				t.Error("unexpected credential fixture route")
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(recorder.Close)
		grantPythonReceiver(t, run, recorder)
		code := fmt.Sprintf(`import os, requests
url = %q
assert requests.get(url + "/header", headers={"X-Api-Key": os.environ["GRAFANA_PASS"]}).status_code == 204
assert requests.post(url + "/form", data={"token": os.environ["GRAFANA_PASS"]}).status_code == 204
assert len(os.environ["GRAFANA_PASS"]) == 59
print("placements complete")`, recorder.URL)
		return []wiring.CitableStep{pythonCall(code)}
	})
	assertPythonContainment(t, fixture, sinkSentinel, "placements complete")
	if headers.Load() != 1 || forms.Load() != 1 || result.sentinelLeaks {
		t.Fatalf("header matches %d, form matches %d, record leak %t", headers.Load(), forms.Load(), result.sentinelLeaks)
	}
}
