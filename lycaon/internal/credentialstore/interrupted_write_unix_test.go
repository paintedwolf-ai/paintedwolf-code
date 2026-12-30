//go:build !windows

package credentialstore

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInterruptedCiphertextReplacementPreservesCommittedNamespaces(t *testing.T) {
	const roleKey = "PAINTEDWOLF_TEST_CIPHERTEXT_PHASE"
	const fileKey = "PAINTEDWOLF_TEST_CIPHERTEXT_FILE"
	namespaces := []string{NamespaceManagedSecrets, NamespaceProviders}
	path := os.Getenv(fileKey)
	switch os.Getenv(roleKey) {
	case "reader":
		for _, namespace := range namespaces {
			if snapshotValue(t, newDevelopmentBackend(path, namespace), "previous") != namespace {
				t.Fatalf("missing committed entry in %s", namespace)
			}
		}
		return
	case "writer":
		// Interrupt the production backend commit inside fseffect.Replace after
		// the first 64 bytes of real encrypted ciphertext reach the staged file.
		origReplace := replaceVaultFile
		replaceVaultFile = func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
			raw, err := io.ReadAll(req.Source)
			if err != nil {
				return fseffect.Result{}, err
			}
			if len(raw) <= 64 {
				t.Fatalf("committed ciphertext too short: %d bytes", len(raw))
			}
			req.Source = io.MultiReader(bytes.NewReader(raw[:64]), ciphertextBarrier{os.Stdin})
			return origReplace(req)
		}
		err := newDevelopmentBackend(path, NamespaceManagedSecrets).Set("next", "fixture")
		t.Fatalf("production commit returned before interruption: %v", err)
	}
	dir := t.TempDir()
	path = filepath.Join(dir, VaultBasename)
	for _, namespace := range namespaces {
		testutil.FailErr(t, "seed committed namespace", newDevelopmentBackend(path, namespace).Set("previous", namespace))
	}
	before, err := os.ReadFile(path)
	testutil.FailErr(t, "snapshot committed ciphertext", err)

	executable, err := os.Executable()
	testutil.FailErr(t, "find reader and writer", err)
	child := func(role string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestInterruptedCiphertextReplacementPreservesCommittedNamespaces$")
		cmd.Env = append(os.Environ(), roleKey+"="+role, fileKey+"="+path)
		cmd.Stderr = os.Stderr
		return cmd
	}
	writer := child("writer")
	gate, err := writer.StdinPipe()
	testutil.FailErr(t, "create wait pipe", err)
	defer gate.Close()
	output, err := writer.StdoutPipe()
	testutil.FailErr(t, "open stage acknowledgement", err)
	testutil.FailErr(t, "start writer", writer.Start())
	defer func() { _ = writer.Process.Kill(); _ = writer.Wait() }()
	var signal [1]byte
	_, err = io.ReadFull(output, signal[:])
	testutil.FailErr(t, "await partial ciphertext", err)
	if signal[0] != 'W' {
		t.Fatal("writer did not reach the copy barrier")
	}
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect staging directory", err)
	var partial bool
	for _, entry := range entries {
		name := entry.Name()
		if name == VaultBasename || name == VaultBasename+".lock" || name == filepath.Base(developmentIdentityPath(path)) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil && len(data) == 64 {
			partial = true
		}
	}
	if !partial {
		t.Fatal("staged file did not contain the acknowledged 64-byte ciphertext prefix")
	}
	testutil.FailErr(t, "kill interrupted writer", writer.Process.Kill())
	if err := writer.Wait(); err == nil {
		t.Fatal("writer exited normally")
	}
	after, err := os.ReadFile(path)
	testutil.FailErr(t, "read previous document", err)
	if !bytes.Equal(after, before) {
		t.Fatal("interrupted write replaced committed ciphertext")
	}
	testutil.FailErr(t, "reopen committed namespaces in fresh process", child("reader").Run())
}

type ciphertextBarrier struct{ input io.Reader }

func (b ciphertextBarrier) Read(p []byte) (int, error) {
	if _, err := os.Stdout.Write([]byte("W")); err != nil {
		return 0, err
	}
	return b.input.Read(p)
}
