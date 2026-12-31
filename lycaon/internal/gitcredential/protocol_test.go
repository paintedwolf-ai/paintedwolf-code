package gitcredential

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type memoryBackend struct {
	credential Credential
	stored     Credential
	erased     Credential
	storeCalls int
}

func (b *memoryBackend) Get(Credential) (Credential, bool, error) {
	return b.credential, b.credential.Username != "", nil
}

func (b *memoryBackend) Store(credential Credential) error {
	b.storeCalls++
	b.stored = credential
	return nil
}

func (b *memoryBackend) Erase(credential Credential) error {
	b.erased = credential
	return nil
}

func TestGetWritesGitCredentialProtocol(t *testing.T) {
	Backend := &memoryBackend{credential: Credential{Username: "octocat", Password: "token"}}
	var out bytes.Buffer
	testutil.FailErr(t, "get", runWithBackend(
		"get", strings.NewReader("protocol=https\nhost=github.com\n\n"), &out, Backend,
	))
	if got := out.String(); got != "username=octocat\npassword=token\n\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestStoreRequiresCompleteCredential(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request string
	}{
		{"missing protocol", "host=github.com\nusername=octocat\npassword=token\n\n"},
		{"missing host", "protocol=https\nusername=octocat\npassword=token\n\n"},
		{"missing username", "protocol=https\nhost=github.com\npassword=token\n\n"},
		{"missing password", "protocol=https\nhost=github.com\nusername=octocat\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &memoryBackend{}
			testutil.FailErr(t, "store "+tc.name, runWithBackend("store", strings.NewReader(tc.request), io.Discard, backend))
			if backend.storeCalls != 0 {
				t.Fatalf("storeCalls = %d, want 0 for %s (stored=%+v)", backend.storeCalls, tc.name, backend.stored)
			}
		})
	}

	backend := &memoryBackend{}
	request := "protocol=https\nhost=github.com\nusername=octocat\npassword=token\n\n"
	testutil.FailErr(t, "store complete", runWithBackend("store", strings.NewReader(request), io.Discard, backend))
	want := Credential{Protocol: "https", Host: "github.com", Username: "octocat", Password: "token"}
	if backend.storeCalls != 1 || backend.stored != want {
		t.Fatalf("storeCalls=%d stored=%+v, want 1 and %+v", backend.storeCalls, backend.stored, want)
	}
}

func TestHostPortAndProtocolMapping(t *testing.T) {
	host, port := splitHostPort("github.example:8443")
	if host != "github.example" || port != 8443 {
		t.Fatalf("host/port = %q/%d", host, port)
	}
	got, err := keychainProtocol("https")
	testutil.FailErr(t, "map protocol", err)
	if got != "htps" {
		t.Fatalf("protocol = %q", got)
	}
}
