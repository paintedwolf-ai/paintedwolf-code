//go:build linux || darwin

package gitcredential

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The test process stands in for the served git process and for the helper.
func serveForSelf(t *testing.T, store Backend) *Service {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	service, err := Serve(t.Context(), ServeOptions{GitBinary: self, Store: store})
	testutil.FailErr(t, "serve", err)
	t.Cleanup(func() { _ = service.Close() })
	testutil.FailErr(t, "bind the served invocation", service.Bind(os.Getpid()))
	return service
}

// helperChild runs this test binary's helper verb as a child of the test, the
// production shape of a helper Git started.
func helperChild(t *testing.T, socket, host string) string {
	t.Helper()
	output, _ := helperOperation(t, socket, "get", "protocol=https\nhost="+host+"\n\n")
	return output
}

func helperOperation(t *testing.T, socket, operation, input string) (string, error) {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	cmd := exec.Command(self, "-test.run", "^TestHelperChildProcess$")
	cmd.Env = append(os.Environ(), "PW_HELPER_CHILD=1", "PW_HELPER_OPERATION="+operation, SocketEnv+"="+socket)
	cmd.Stdin = strings.NewReader(input)
	output, err := cmd.Output()
	return string(output), err
}

func TestServiceAnswersOnlyTheBoundInvocation(t *testing.T) {
	store := developmentVault(t)
	testutil.FailErr(t, "seed", store.Store(Credential{Protocol: "https", Host: "bound.example", Username: "alice", Password: "secret"}))
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)

	// Another process running the served git binary is not the invocation.
	other := exec.Command("/bin/sleep", "30")
	testutil.FailErr(t, "start another invocation", other.Start())
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	elsewhere, err := Serve(t.Context(), ServeOptions{GitBinary: self, Store: store})
	testutil.FailErr(t, "serve", err)
	defer func() { _ = elsewhere.Close() }()
	testutil.FailErr(t, "bind another invocation", elsewhere.Bind(other.Process.Pid))
	if out := helperChild(t, elsewhere.Path(), "bound.example"); strings.Contains(out, "password=") {
		t.Fatalf("helper outside the bound invocation received a credential: %q", out)
	}
	if err := elsewhere.Bind(os.Getpid()); err == nil {
		t.Fatal("a bound service was rebound")
	}

	// A service never bound answers nobody once the request deadline passes.
	unbound, err := serve(t.Context(), ServeOptions{GitBinary: self, Store: store}, func(s *Service) { s.deadline = 500 * time.Millisecond })
	testutil.FailErr(t, "serve", err)
	defer func() { _ = unbound.Close() }()
	if out := helperChild(t, unbound.Path(), "bound.example"); strings.Contains(out, "password=") {
		t.Fatalf("unbound service answered: %q", out)
	}

	// A helper that connects before the bind waits for it.
	connected := make(chan struct{}, 1)
	late, err := serve(t.Context(), ServeOptions{GitBinary: self, Store: store}, func(s *Service) {
		s.accepted = func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	testutil.FailErr(t, "serve", err)
	defer func() { _ = late.Close() }()
	go func() {
		<-connected
		_ = late.Bind(os.Getpid())
	}()
	if out := helperChild(t, late.Path(), "bound.example"); !strings.Contains(out, "password=secret") {
		t.Fatalf("helper connecting before the bind = %q", out)
	}

	// A fresh service binding an exited process records the error and refuses retries.
	exited := exec.Command("true")
	testutil.FailErr(t, "run exited process", exited.Run())
	forExited, err := Serve(t.Context(), ServeOptions{GitBinary: self, Store: store})
	testutil.FailErr(t, "serve for exited pid", err)
	defer func() { _ = forExited.Close() }()
	if err := forExited.Bind(exited.Process.Pid); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("first bind of exited process = %v, want not-running error", err)
	}
	if bindErr := forExited.binding.BindError(); bindErr == nil || !strings.Contains(bindErr.Error(), "is not running") {
		t.Fatalf("recorded BindError = %v, want not-running error", bindErr)
	}
	if err := forExited.Bind(os.Getpid()); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("retry bind after failed first bind = %v, want already-bound error", err)
	}
	if out := helperChild(t, forExited.Path(), "bound.example"); strings.Contains(out, "password=") {
		t.Fatalf("service bound to exited process answered: %q", out)
	}
}

func TestServiceAnswersHelperOperationsForVerifiedPeers(t *testing.T) {
	store := developmentVault(t)
	service := serveForSelf(t, store)
	var out bytes.Buffer
	_, err := helperOperation(t, service.Path(), "store", "protocol=https\nhost=example.com\nusername=alice\npassword=secret\n\n")
	testutil.FailErr(t, "store", err)
	got, err := helperOperation(t, service.Path(), "get", "protocol=https\nhost=example.com\n\n")
	testutil.FailErr(t, "get", err)
	if !strings.Contains(got, "username=alice\npassword=secret\n\n") {
		t.Fatalf("get output = %q", got)
	}
	_, err = helperOperation(t, service.Path(), "erase", "protocol=https\nhost=example.com\n")
	testutil.FailErr(t, "erase", err)
	got, err = helperOperation(t, service.Path(), "get", "protocol=https\nhost=example.com\n\n")
	testutil.FailErr(t, "get after erase", err)
	if strings.Contains(got, "password") {
		t.Fatalf("erased credential served: %q", got)
	}
	// The service's own process is not beneath the invocation it serves.
	if err := Forward("get", service.Path(), strings.NewReader("protocol=https\nhost=example.com\n\n"), &out); err == nil && out.Len() != 0 {
		t.Fatalf("the serving process itself was answered: %q", out.String())
	}
	if err := Forward("steal", service.Path(), strings.NewReader(""), &out); err == nil {
		t.Fatal("unknown operation was forwarded")
	}
	if err := Forward("get", "", strings.NewReader(""), &out); err == nil {
		t.Fatal("missing socket was accepted")
	}
	if err := Forward("get", "relative/credential", strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "not an absolute path") {
		t.Fatalf("relative socket path = %v", err)
	}
	path := service.Path()
	testutil.FailErr(t, "close", service.Close())
	testutil.FailErr(t, "repeat close", service.Close())
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket remained after close: %v", err)
	}
}

func TestServiceRefusesPeersOutsideTheServedGitProcess(t *testing.T) {
	store := developmentVault(t)
	testutil.FailErr(t, "seed", store.Store(Credential{Protocol: "https", Host: "example.com", Username: "alice", Password: "secret"}))
	service, err := Serve(t.Context(), ServeOptions{GitBinary: "/bin/sh", Store: store})
	testutil.FailErr(t, "serve for a foreign git", err)
	defer func() { _ = service.Close() }()
	testutil.FailErr(t, "bind", service.Bind(os.Getpid()))
	if out := helperChild(t, service.Path(), "example.com"); strings.Contains(out, "password=") {
		t.Fatalf("peer beneath no served git binary received a credential: %q", out)
	}
	if _, err := Serve(t.Context(), ServeOptions{GitBinary: ""}); err == nil {
		t.Fatal("service started without a served git binary")
	}
	if _, err := Serve(t.Context(), ServeOptions{GitBinary: "/missing/git"}); err == nil {
		t.Fatal("service started for a missing git binary")
	}
}

func TestServiceCancellationClosesTheSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	service, err := Serve(ctx, ServeOptions{GitBinary: self, Store: developmentVault(t)})
	testutil.FailErr(t, "serve", err)
	cancel()
	deadline := make(chan struct{})
	go func() { service.wg.Wait(); close(deadline) }()
	<-deadline
	if conn, err := net.Dial("unix", service.Path()); err == nil {
		_ = conn.Close()
		t.Fatal("socket accepted connections after cancellation")
	}
}

func TestServicePeerVerificationReadsKernelFacts(t *testing.T) {
	// A child shell connecting through this executable's helper verb is the production shape.
	store := developmentVault(t)
	testutil.FailErr(t, "seed", store.Store(Credential{Protocol: "https", Host: "child.example", Username: "alice", Password: "secret"}))
	service := serveForSelf(t, store)
	if output := helperChild(t, service.Path(), "child.example"); !strings.Contains(output, "password=secret") {
		t.Fatalf("child helper output = %q", output)
	}
}

// A scoped service answers get only for admitted recipients whose found
// credential its release let go, asks only when something was found, and
// never lets the helper write or remove the user's saved credentials.
func TestScopedServiceAnswersOnlyAdmittedRecipients(t *testing.T) {
	store := developmentVault(t)
	for _, host := range []string{"admitted.example", "other.example"} {
		testutil.FailErr(t, "seed", store.Store(Credential{Protocol: "https", Host: host, Username: "alice", Password: "secret-" + host}))
	}
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	release, asked := false, 0
	scope := &Scope{Release: func(r Recipient, c Credential) bool {
		asked++
		if r.Host != "admitted.example" || c.Password != "secret-admitted.example" {
			t.Errorf("release reviewed %+v with %q", r, c.Password)
		}
		return release
	}}
	service, err := Serve(t.Context(), ServeOptions{GitBinary: self, Store: store, Scope: scope})
	testutil.FailErr(t, "serve", err)
	t.Cleanup(func() { _ = service.Close() })
	testutil.FailErr(t, "bind", service.Bind(os.Getpid()))

	scopedGet := func(label, host string) string {
		t.Helper()
		out, err := helperOperation(t, service.Path(), "get", "protocol=https\nhost="+host+"\n\n")
		testutil.FailErr(t, label, err)
		return out
	}

	if out := scopedGet("get before admission", "admitted.example"); strings.Contains(out, "password=") {
		t.Fatalf("answered before admission: %q", out)
	}
	scope.Admit(Recipient{Protocol: "https", Host: "admitted.example", Username: "alice"})
	if out := scopedGet("get declined recipient", "admitted.example"); strings.Contains(out, "password=") || len(scope.Declined()) != 1 {
		t.Fatalf("answered an admitted recipient its release declined: %q, declined %v", out, scope.Declined())
	}
	release = true
	for range 2 {
		if out := scopedGet("get admitted recipient", "admitted.example"); !strings.Contains(out, "password=secret-admitted.example") {
			t.Fatalf("admitted recipient = %q", out)
		}
	}
	scope.Admit(Recipient{Protocol: "https", Host: "unsaved.example"})
	if out := scopedGet("get unsaved recipient", "unsaved.example"); strings.Contains(out, "password=") {
		t.Fatalf("answered a recipient with nothing saved: %q", out)
	}
	if asked != 2 {
		t.Fatalf("release asked %d times; want one decline and one release reused by the retry, none for nothing saved", asked)
	}
	if out := scopedGet("get outside scope", "other.example"); strings.Contains(out, "password=") {
		t.Fatalf("recipient outside the scope answered: %q", out)
	}
	eraseOut, err := helperOperation(t, service.Path(), "erase", "protocol=https\nhost=admitted.example\n\n")
	testutil.FailErr(t, "scoped erase", err)
	if strings.Contains(eraseOut, "password=") {
		t.Fatalf("scoped erase returned credential output: %q", eraseOut)
	}
	storeOut, err := helperOperation(t, service.Path(), "store", "protocol=https\nhost=admitted.example\nusername=mallory\npassword=planted\n\n")
	testutil.FailErr(t, "scoped store", err)
	if strings.Contains(storeOut, "password=") {
		t.Fatalf("scoped store returned credential output: %q", storeOut)
	}
	if got, ok, err := store.Get(Credential{Protocol: "https", Host: "admitted.example"}); err != nil || !ok || got.Password != "secret-admitted.example" {
		t.Fatalf("scoped helper changed the store: %+v %v %v", got, ok, err)
	}
}

func TestHelperChildProcess(t *testing.T) {
	if os.Getenv("PW_HELPER_CHILD") != "1" {
		// Only a helper child started by another test runs the forward.
		return
	}
	if err := Forward(os.Getenv("PW_HELPER_OPERATION"), os.Getenv(SocketEnv), os.Stdin, os.Stdout); err != nil {
		t.Fatalf("forward: %v", err)
	}
}
