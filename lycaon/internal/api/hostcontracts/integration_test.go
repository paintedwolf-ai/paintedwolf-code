package hostcontracts

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestServerEndToEnd(t *testing.T) {
	sessionFixture := storetest.New(t)

	dir := t.TempDir()
	store := sessionFixture
	mock := llm.NewMockProvider(contractfixture.TestMockConfig(t))
	mgr := session.NewHost(store, session.Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: store, Projects: project.NewSQLRegistry(sessionFixture.DB()), Sessions: mgr}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpServer := &http.Server{Handler: srv}
	go httpServer.Serve(listener)
	t.Cleanup(func() {
		_ = httpServer.Close()
	})

	baseURL := fmt.Sprintf("http://%s", listener.Addr().String())

	healthReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/health", nil)
	resp, err := http.DefaultClient.Do(healthReq)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	openBody := fmt.Sprintf(`{"roots":[{"path":%q}]}`, dir)
	resp, err = contractfixture.AuthedHTTPPost(baseURL+"/v1/projects", "application/json", openBody)
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status = %d body = %s", resp.StatusCode, string(contractfixture.ReadBody(t, resp)))
	}
	var opened wire.Project
	if err := json.NewDecoder(resp.Body).Decode(&opened); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	resp.Body.Close()

	createBody := fmt.Sprintf(`{"project_id":%q,"posture":"build"}`, opened.ID)
	resp, err = contractfixture.AuthedHTTPPost(baseURL+"/v1/sessions", "application/json", createBody)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create session status = %d body = %s", resp.StatusCode, string(contractfixture.ReadBody(t, resp)))
	}

	var sess wire.Session
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	resp.Body.Close()
	sess = contractfixture.WaitSessionPrepared(t, baseURL, sess)

	resp, err = contractfixture.AuthedHTTPGet(baseURL + "/v1/sessions/" + sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get session status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = contractfixture.AuthedHTTPGet(baseURL + "/v1/projects")
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list projects status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	var before wire.Session
	resp, err = contractfixture.AuthedHTTPGet(baseURL + "/v1/sessions/" + sess.ID)
	if err != nil {
		t.Fatalf("get session before prompt: %v", err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	resp.Body.Close()

	contractfixture.AcceptPrompt(t, baseURL, sess.ID, "hello")
	_, streamURL := contractfixture.WaitForAssistantStream(t, baseURL, sess.ID)

	content, sawDone := contractfixture.ReadSSEStreamFromPath(t, baseURL, streamURL)
	if !sawDone {
		t.Fatal("expected stream done")
	}
	if !strings.Contains(content, "I understand") {
		t.Fatalf("stream content = %q", content)
	}

	resp, err = contractfixture.AuthedHTTPGet(baseURL + "/v1/sessions/" + sess.ID)
	if err != nil {
		t.Fatalf("get session after prompt: %v", err)
	}
	var after wire.Session
	if err := json.NewDecoder(resp.Body).Decode(&after); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	resp.Body.Close()
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatal("expected updated_at to advance after prompt")
	}
}
