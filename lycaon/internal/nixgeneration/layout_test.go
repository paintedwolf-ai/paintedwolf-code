package nixgeneration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func nixFixture(t *testing.T, output string, image []byte) string {
	t.Helper()
	root := filepath.Join(output, "lib", "painted-wolf-code")
	executable := filepath.Join(root, "bin", "pw")
	testutil.FailErr(t, "create fixture", os.MkdirAll(filepath.Dir(executable), 0o755))
	testutil.FailErr(t, "write image", os.WriteFile(executable, image, 0o555))
	receipt, err := json.Marshal(nixReceipt{FormatVersion: 1, Output: output, NixStore: "/tools/nix/bin/nix-store"})
	testutil.FailErr(t, "encode receipt", err)
	testutil.FailErr(t, "write receipt", os.WriteFile(filepath.Join(root, "nix-layout.json"), receipt, 0o444))
	digest := sha256.Sum256(image)
	manifest, err := json.Marshal(map[string]any{
		"format_version": 2, "package": "painted-wolf-code", "version": "1.0.2", "architecture": "x86_64", "install_root": root,
		"executables": []any{map[string]any{"path": executable, "sha256": hex.EncodeToString(digest[:]), "size": len(image)}},
		"payload": []any{
			map[string]any{"path": "bin", "kind": "directory", "mode": 0o755, "sha256": nil, "size": nil, "target": nil},
			map[string]any{"path": "bin/pw", "kind": "file", "mode": 0o755, "sha256": hex.EncodeToString(digest[:]), "size": len(image), "target": nil},
		},
	})
	testutil.FailErr(t, "encode manifest", err)
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(root, "manifest.json"), manifest, 0o444))
	return executable
}

func TestNixGenerationUsesTheRunningImageAfterProfileSwitch(t *testing.T) {
	root := t.TempDir()
	first := nixFixture(t, filepath.Join(root, "store", "generation-A"), []byte("image A"))
	second := nixFixture(t, filepath.Join(root, "store", "generation-B"), []byte("image B"))
	// The kernel supplies the real ELF path; changing a profile cannot alter it.
	layout, err := readLayout(first, bytes.NewReader([]byte("image A")))
	testutil.FailErr(t, "resolve running generation", err)
	if layout == nil || filepath.Join(layout.Root, "bin", "pw") != first {
		t.Fatalf("wrong generation: %+v", layout)
	}
	if _, err := readLayout(second, bytes.NewReader([]byte("image A"))); err == nil {
		t.Fatal("accepted old descriptor against new generation")
	}
}

func TestLayoutRequiresExplicitReceiptAndExactManifest(t *testing.T) {
	executable := nixFixture(t, filepath.Join(t.TempDir(), "custom-store", "output"), []byte("image"))
	root := filepath.Dir(filepath.Dir(executable))
	testutil.FailErr(t, "make receipt replaceable", os.Chmod(filepath.Join(root, "nix-layout.json"), 0o600))
	raw, err := os.ReadFile(filepath.Join(root, "nix-layout.json"))
	testutil.FailErr(t, "read receipt", err)
	valid := string(raw)
	read := func(receipt string) (*Layout, error) {
		testutil.FailErr(t, "replace receipt", os.WriteFile(filepath.Join(root, "nix-layout.json"), []byte(receipt), 0o600))
		return readLayout(executable, bytes.NewReader([]byte("image")))
	}
	padded := valid + strings.Repeat(" ", 16384-len(valid))
	if layout, err := read(padded); err != nil || layout == nil || layout.Root != root {
		t.Fatalf("receipt at the size limit = %+v, %v", layout, err)
	}
	const foreign = "does not describe the running executable"
	for _, tc := range []struct{ old, changed, want string }{
		{`"output":"`, `"output":"relative`, foreign},
		{`"output":"`, `"output":"/other`, foreign},
		{`"format_version":1`, `"format_version":2`, foreign},
		{`"format_version":1`, `"format_version":1,"trusted":true`, "unknown field"},
		{valid, valid + "{}", "trailing data"},
		{valid, padded + " ", "too large"},
	} {
		changed := strings.Replace(valid, tc.old, tc.changed, 1)
		if changed == valid {
			t.Fatalf("receipt %s has no %s", valid, tc.old)
		}
		if _, err := read(changed); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("receipt with %s = %v, want %q", tc.changed, err, tc.want)
		}
	}
	testutil.FailErr(t, "remove receipt", os.Remove(filepath.Join(root, "nix-layout.json")))
	layout, err := readLayout(executable, bytes.NewReader([]byte("image")))
	if err != nil || layout != nil {
		t.Fatalf("store-looking paths must not classify ownership: %+v %v", layout, err)
	}
}

func TestNixGenerationRefusesChangedImageAndMalformedManifest(t *testing.T) {
	executable := nixFixture(t, filepath.Join(t.TempDir(), "generation"), []byte("image"))
	if _, err := readLayout(executable, bytes.NewReader([]byte("changed"))); err == nil {
		t.Fatal("changed image accepted")
	}
	root := filepath.Dir(filepath.Dir(executable))
	if _, err := readLayout(filepath.Join(root, "bin", "unlisted"), bytes.NewReader([]byte("image"))); err == nil {
		t.Fatal("unlisted executable accepted")
	}
	testutil.FailErr(t, "make manifest replaceable", os.Chmod(filepath.Join(root, "manifest.json"), 0o600))
	wrongPkg := strings.Replace(func() string {
		b, _ := os.ReadFile(filepath.Join(root, "manifest.json"))
		return string(b)
	}(), `"painted-wolf-code"`, `"other-package"`, 1)
	testutil.FailErr(t, "write wrong package manifest", os.WriteFile(filepath.Join(root, "manifest.json"), []byte(wrongPkg), 0o600))
	if _, err := readLayout(executable, bytes.NewReader([]byte("image"))); err == nil {
		t.Fatal("foreign package manifest accepted")
	}
	testutil.FailErr(t, "corrupt manifest", os.WriteFile(filepath.Join(root, "manifest.json"), []byte("{}"), 0o600))
	if _, err := readLayout(executable, bytes.NewReader([]byte("image"))); err == nil {
		t.Fatal("unknown manifest accepted")
	}
}
