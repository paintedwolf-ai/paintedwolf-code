package sshproxy

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestObserveKnownHostKeySupportsOpenSSHMatching(t *testing.T) {
	_, priv1, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "key1", err)
	signer1, err := ssh.NewSignerFromKey(priv1)
	testutil.FailErr(t, "signer1", err)
	pub1B64 := base64.StdEncoding.EncodeToString(signer1.PublicKey().Marshal())

	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "key2", err)
	signer2, err := ssh.NewSignerFromKey(priv2)
	testutil.FailErr(t, "signer2", err)
	pub2B64 := base64.StdEncoding.EncodeToString(signer2.PublicKey().Marshal())

	_, revokedPriv, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "revoked key", err)
	revoked, err := ssh.NewSignerFromKey(revokedPriv)
	testutil.FailErr(t, "revoked signer", err)
	revokedB64 := base64.StdEncoding.EncodeToString(revoked.PublicKey().Marshal())

	salt := []byte("0123456789abcdef0123")
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte("[hashed.example]:2222"))
	hashedToken := "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	knownFile := filepath.Join(t.TempDir(), "known_hosts")
	content := strings.Join([]string{
		"# comment",
		"git.example,[git.example]:22 ssh-ed25519 " + pub1B64,
		"*.corp.example,!blocked.corp.example ssh-ed25519 " + pub1B64,
		"@revoked revoked.example ssh-ed25519 " + revokedB64,
		hashedToken + " ssh-ed25519 " + pub2B64,
	}, "\n") + "\n"
	testutil.FailErr(t, "write known_hosts", os.WriteFile(knownFile, []byte(content), 0o600))

	for _, tc := range []struct {
		host      string
		port      uint16
		presented ssh.PublicKey
		expected  ssh.PublicKey
	}{
		{"git.example", 22, signer1.PublicKey(), nil},
		{"git.example", 22, signer2.PublicKey(), signer1.PublicKey()},
		{"allowed.corp.example", 22, signer2.PublicKey(), signer1.PublicKey()},
		{"blocked.corp.example", 22, signer2.PublicKey(), nil},
		{"revoked.example", 22, revoked.PublicKey(), nil},
		{"hashed.example", 2222, signer1.PublicKey(), signer2.PublicKey()},
	} {
		t.Run(tc.host, func(t *testing.T) {
			got := ObserveKnownHostKey([]string{knownFile}, tc.host, tc.port, tc.presented.Marshal())
			if got.PresentedFingerprint != ssh.FingerprintSHA256(tc.presented) {
				t.Fatalf("lost presented key: %+v", got)
			}
			if tc.expected == nil {
				if got.KnownFingerprint != "" || got.KnownFile != "" {
					t.Fatalf("unexpected key conflict: %+v", got)
				}
			} else if got.KnownFingerprint != ssh.FingerprintSHA256(tc.expected) || got.KnownFile != knownFile {
				t.Fatalf("missing known key conflict: %+v", got)
			}
		})
	}
}

func TestParseDirectSSHInvocation(t *testing.T) {
	home := t.TempDir()
	expKey := filepath.Join(home, ".ssh", "deploy_ed25519")
	port := uint16(2222)
	inv := ParseDirectSSHInvocation(
		[]string{"ssh", "-p", strconv.Itoa(int(port)), "-i", expKey, "-o", "StrictHostKeyChecking=yes", "git@example.com", "uname", "-a"},
		[]string{"SSH_AUTH_SOCK=/tmp/agent.sock"},
		home,
	)
	if inv.Host != "example.com" || inv.Port != port || inv.Destination != "example.com:2222" || inv.StrictHostKeyChecking != "yes" || inv.IdentityAgent != "/tmp/agent.sock" {
		t.Fatalf("parsed invocation = %+v", inv)
	}
	if !IsSSHTrustPath(filepath.Join(home, ".ssh", "known_hosts"), nil) || !IsSSHClientReadProbe(expKey) {
		t.Fatal("IsSSHTrustPath or IsSSHClientReadProbe returned false")
	}
}
