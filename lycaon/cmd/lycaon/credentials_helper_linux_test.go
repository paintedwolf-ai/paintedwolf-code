package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/gitcredential"
	"github.com/lycaon/lycaon/internal/testutil"
)

type helperStore struct {
	memoryGitCredentials
}

func (m *helperStore) Get(query gitcredential.Credential) (gitcredential.Credential, bool, error) {
	value, found := m.entries[query.Protocol+"://"+query.Host]
	return value, found, nil
}

func TestProtectedCredentialHelperAnswersAuthorizedGit(t *testing.T) {
	self, err := os.Executable()
	testutil.FailErr(t, "locate helper fixture", err)
	store := &helperStore{memoryGitCredentials{entries: map[string]gitcredential.Credential{}}}
	testutil.FailErr(t, "seed credential", store.Store(gitcredential.Credential{Protocol: "https", Host: "example.test", Username: "reader", Password: "synthetic"}))
	service, err := gitcredential.Serve(t.Context(), gitcredential.ServeOptions{GitBinary: self, Store: store})
	testutil.FailErr(t, "start helper service", err)
	defer func() { _ = service.Close() }()
	testutil.FailErr(t, "bind Git invocation", service.Bind(os.Getpid()))
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestProtectedCredentialHelperProcess$")
	cmd.Env = append(os.Environ(), "PW_TEST_CREDENTIAL_HELPER=1", gitcredential.SocketEnv+"="+service.Path())
	if dir := os.Getenv("PW_GO_CHILD_COVERDIR"); dir != "" && testing.CoverMode() != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
	}
	cmd.Stdin = strings.NewReader("protocol=https\nhost=example.test\n\n")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "username=reader\npassword=synthetic\n\n") {
		t.Fatalf("credential helper output = %q, error = %v", out, err)
	}
}

func TestProtectedCredentialHelperProcess(t *testing.T) {
	if os.Getenv("PW_TEST_CREDENTIAL_HELPER") != "1" {
		return
	}
	if !configdir.IsDevelopmentBuild() {
		os.Args = []string{os.Args[0], "git-credential-vault", "get"}
		main()
	}
	if code := runGitCredentialVault([]string{"get"}); code != 0 {
		t.Fatalf("credential helper exit code = %d", code)
	}
}
