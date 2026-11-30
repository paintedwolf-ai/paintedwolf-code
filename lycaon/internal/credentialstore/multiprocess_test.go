package credentialstore

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAcknowledgedNamespaceWritesSurviveSeparateProcesses(t *testing.T) {
	const worker = "PAINTEDWOLF_TEST_VAULT_WRITER"
	namespaces := []string{NamespaceProviders, NamespaceWebResearch, NamespaceMCPOAuth, NamespaceMCPCredentials, NamespaceSecretFingerprint, NamespaceManagedSecrets, NamespaceGitCredentials, NamespaceCredentialFiles, NamespaceHostIdentity, NamespaceDaemonToken}
	if role := os.Getenv(worker); role != "" {
		path := os.Getenv("PAINTEDWOLF_TEST_VAULT_FILE")
		if role != "reader" {
			var token [1]byte
			_, err := io.ReadFull(os.Stdin, token[:])
			testutil.FailErr(t, "await writer start", err)
		}
		for _, namespace := range namespaces {
			backend := newDevelopmentBackend(path, namespace)
			if role == "reader" {
				for _, id := range []string{"left", "right"} {
					if snapshotValue(t, backend, id) != namespace+"-fixture-"+id {
						t.Fatalf("acknowledged write missing from %s", namespace)
					}
				}
			} else {
				testutil.FailErr(t, "write "+namespace, backend.Set(role, namespace+"-fixture-"+role))
			}
		}
		return
	}
	path := filepath.Join(t.TempDir(), VaultBasename)
	executable, err := os.Executable()
	testutil.FailErr(t, "find runner", err)
	command := func(role string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestAcknowledgedNamespaceWritesSurviveSeparateProcesses$")
		cmd.Env = append(os.Environ(), worker+"="+role, "PAINTEDWOLF_TEST_VAULT_FILE="+path)
		cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
		return cmd
	}
	var writers []*exec.Cmd
	var gates []io.WriteCloser
	for _, role := range []string{"left", "right"} {
		cmd := command(role)
		gate, err := cmd.StdinPipe()
		testutil.FailErr(t, "create start pipe", err)
		testutil.FailErr(t, "start writer", cmd.Start())
		writers = append(writers, cmd)
		gates = append(gates, gate)
	}
	for _, gate := range gates {
		_, err := fmt.Fprint(gate, "1")
		testutil.FailErr(t, "release writer", err)
		testutil.FailErr(t, "close start pipe", gate.Close())
	}
	for _, cmd := range writers {
		testutil.FailErr(t, "wait for writer", cmd.Wait())
	}
	testutil.FailErr(t, "verify from a fresh reader", command("reader").Run())
}
