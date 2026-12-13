package gitcredential

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestProtectedForwardingChecksIdentityBeforeReadingCredentials(t *testing.T) {
	store := developmentVault(t)
	service := serveForSelf(t, store)
	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	refused, err := Serve(t.Context(), ServeOptions{GitBinary: "/bin/sh", Store: store})
	testutil.FailErr(t, "serve for another Git", err)
	t.Cleanup(func() { _ = refused.Close() })
	testutil.FailErr(t, "bind", refused.Bind(os.Getpid()))
	for _, tc := range []struct {
		name     string
		socket   string
		wantRead bool
	}{
		{"accepted", service.Path(), true},
		{"refused", refused.Path(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), self, "-test.run", "^TestProtectedForwardingChild$")
			cmd.Env = append(os.Environ(), SocketEnv+"="+tc.socket)
			if dir := os.Getenv("PW_GO_CHILD_COVERDIR"); dir != "" && testing.CoverMode() != "" {
				cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
			}
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), "handled protected request") != tc.wantRead {
				t.Fatalf("protected forwarding = %v, %s", err, out)
			}
		})
	}
	got, ok, err := store.Get(Credential{Protocol: "https", Host: "protected.example"})
	if err != nil || !ok || got.Password != "synthetic" {
		t.Fatalf("stored credential = %+v, %v, %v", got, ok, err)
	}
}

func TestProtectedForwardingChild(t *testing.T) {
	socket := os.Getenv(SocketEnv)
	if socket == "" {
		return
	}
	input := &protectedInput{t: t, data: strings.NewReader("protocol=https\nhost=protected.example\nusername=test\npassword=synthetic\n\n")}
	err := ForwardProtected("store", socket, input, io.Discard)
	if (err == nil) != input.read {
		t.Fatalf("protected forwarding = %v, read request = %v", err, input.read)
	}
	if input.read {
		_, _ = os.Stdout.WriteString("handled protected request\n")
	}
}

type protectedInput struct {
	t    *testing.T
	data io.Reader
	read bool
}

func (in *protectedInput) Read(p []byte) (int, error) {
	in.read = true
	dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil || dumpable != 0 {
		in.t.Fatalf("dumpability while reading credentials = %d, %v", dumpable, err)
	}
	return in.data.Read(p)
}
