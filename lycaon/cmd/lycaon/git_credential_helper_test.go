//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitcredential"
	"github.com/lycaon/lycaon/internal/githelper"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitCredentialVaultCommandRoutesAndReportsErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		status  int
		handled bool
		message string
	}{
		{name: "no command"},
		{name: "regular command", args: []string{"serve"}},
		{name: "missing operation", args: []string{"git-credential-vault"}, status: 1, handled: true, message: "usage:"},
		{name: "invalid operation", args: []string{"git-credential-vault", "invalid"}, status: 1, handled: true, message: "unsupported credential operation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			status, handled := gitCredentialVaultCommand(tc.args, strings.NewReader(""), &out, &stderr)
			if status != tc.status || handled != tc.handled || out.Len() != 0 || !strings.Contains(stderr.String(), tc.message) {
				t.Fatalf("command status=%d handled=%v output=%q stderr=%q", status, handled, out.String(), stderr.String())
			}
		})
	}
}

func TestGitCredentialVaultCommandForwardsOnlyToSelectedSocket(t *testing.T) {
	listener, dir, err := githelper.Listen(t.Context(), "probe")
	testutil.FailErr(t, "open disposable credential fixture", err)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
	})
	t.Setenv(gitcredential.SocketEnv, filepath.Join(dir, "probe"))

	type receipt struct {
		request string
		err     error
	}
	seen := make(chan receipt, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			seen <- receipt{err: err}
			return
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)
		var request strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				seen <- receipt{err: err}
				return
			}
			request.WriteString(line)
			if line == "\n" {
				break
			}
		}
		_, err = conn.Write([]byte("username=fixture\n\n"))
		seen <- receipt{request: request.String(), err: err}
	}()

	const input = "protocol=https\nhost=example.invalid\n\n"
	var out, stderr bytes.Buffer
	status, handled := gitCredentialVaultCommand([]string{"git-credential-vault", "get"}, strings.NewReader(input), &out, &stderr)
	if status != 0 || !handled || stderr.Len() != 0 || out.String() != "username=fixture\n\n" {
		t.Fatalf("helper status=%d handled=%v output=%q stderr=%q", status, handled, out.String(), stderr.String())
	}
	got := testutil.Receive(t, "capture disposable helper request", seen)
	testutil.FailErr(t, "read helper request", got.err)
	if got.request != "get\n"+input {
		t.Fatalf("request = %q, want %q", got.request, "get\n"+input)
	}
}
