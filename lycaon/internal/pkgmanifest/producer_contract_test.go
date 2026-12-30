//go:build darwin || linux

package pkgmanifest_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pkgmanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestSharedPackagingProducerManifestContract(t *testing.T) {
	corpus := filepath.Join(testutil.CheckoutRoot(t), "packaging/linux/manifest/testdata")
	for _, arch := range []string{"x86_64", "aarch64"} {
		t.Run(arch, func(t *testing.T) {
			raw := contractRead(t, filepath.Join(corpus, arch+".json"))
			manifest, err := pkgmanifest.Read(bytes.NewReader(raw))
			if err != nil {
				testutil.FailErr(t, "read real producer manifest", err)
			}
			checkPayloadFieldAdmission(t, raw)
			root := t.TempDir()
			elf := contractRead(t, filepath.Join(corpus, arch+".elf"))
			for _, entry := range manifest.Payload {
				path := filepath.Join(root, entry.Path)
				switch entry.Kind {
				case "directory":
					err = os.MkdirAll(path, os.FileMode(entry.Mode))
				case "symlink":
					err = os.Symlink(*entry.Target, path)
					if err == nil {
						info, statErr := os.Lstat(path)
						if statErr != nil {
							testutil.FailErr(t, "stat shared symlink", statErr)
						}
						// Darwin applies the umask to symlinks; materialize the sealed Linux mode
						// without following the link or changing the production verifier.
						if uint32(info.Mode().Perm()) != entry.Mode {
							err = unix.Fchmodat(unix.AT_FDCWD, path, entry.Mode, unix.AT_SYMLINK_NOFOLLOW)
						}
					}
				case "file":
					data := elf
					if !strings.HasPrefix(entry.Path, "bin/") {
						data = contractRead(t, filepath.Join(corpus, "payload", entry.Path))
					}
					err = os.WriteFile(path, data, os.FileMode(entry.Mode))
				}
				if err != nil {
					testutil.FailErr(t, "materialize shared payload", err)
				}
			}
			retained, err := os.OpenRoot(root)
			if err != nil {
				testutil.FailErr(t, "retain payload root", err)
			}
			defer retained.Close()
			if err = manifest.VerifyPayload(retained); err != nil {
				testutil.FailErr(t, "verify producer payload", err)
			}
			for _, entry := range manifest.Executables {
				data := elf
				if strings.HasPrefix(entry.Path, "/usr/bin/") {
					data = contractRead(t, filepath.Join(corpus, "launcher.sh"))
				}
				file, err := os.CreateTemp(t.TempDir(), "executable")
				if err != nil {
					testutil.FailErr(t, "create executable", err)
				}
				if _, err = file.Write(data); err != nil {
					testutil.FailErr(t, "write executable", err)
				}
				if err = pkgmanifest.VerifyOpened(file, entry); err != nil {
					testutil.FailErr(t, "verify producer executable", err)
				}
				if _, err = file.WriteAt([]byte("changed"), 0); err != nil {
					testutil.FailErr(t, "mutate executable", err)
				}
				if pkgmanifest.VerifyOpened(file, entry) == nil {
					t.Fatal("accepted changed executable bytes")
				}
				file.Close()
			}
			for _, mutation := range []string{"unknown version", "missing seal"} {
				var document map[string]any
				if err = json.Unmarshal(raw, &document); err != nil {
					testutil.FailErr(t, "decode fixture for mutation", err)
				}
				if mutation == "unknown version" {
					document["format_version"] = 99
				} else {
					delete(document, "payload")
				}
				bad, err := json.Marshal(document)
				if err != nil {
					testutil.FailErr(t, "marshal mutation", err)
				}
				if _, err = pkgmanifest.Read(bytes.NewReader(bad)); err == nil {
					t.Fatalf("accepted %s", mutation)
				}
			}
		})
	}
}

func contractRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		testutil.FailErr(t, "read shared producer corpus", err)
	}
	return raw
}

// Exercise each tagged field on every producer shape. A nullable field must
// still be present, and its applicable kind determines whether null is valid.
func checkPayloadFieldAdmission(t *testing.T, raw []byte) {
	t.Helper()
	var document map[string]any
	testutil.FailErr(t, "decode producer payload", json.Unmarshal(raw, &document))
	rows := document["payload"].([]any)
	wire := reflect.TypeFor[pkgmanifest.PayloadEntry]()
	seen := map[string]bool{}
	for index, entry := range rows {
		row := entry.(map[string]any)
		kind := row["kind"].(string)
		if kind == "file" && uint32(row["mode"].(float64))&0o111 != 0 {
			continue // Check zero mode independently of executable eligibility.
		}
		if seen[kind] {
			continue
		}
		seen[kind] = true
		if len(row) != wire.NumField() {
			t.Fatalf("%s has %d fields, expected %d", kind, len(row), wire.NumField())
		}
		reject := func(label string, changed map[string]any) {
			t.Helper()
			rows[index] = changed
			bad, err := json.Marshal(document)
			rows[index] = row
			testutil.FailErr(t, "encode changed payload", err)
			if _, err := pkgmanifest.Read(bytes.NewReader(bad)); err == nil {
				t.Fatalf("accepted %s payload with %s", kind, label)
			}
		}
		if kind == "file" {
			file := maps.Clone(row)
			file["mode"] = 0
			rows[index] = file
			encoded, err := json.Marshal(document)
			rows[index] = row
			testutil.FailErr(t, "encode file with no permissions", err)
			_, err = pkgmanifest.Read(bytes.NewReader(encoded))
			testutil.FailErr(t, "accept explicit file mode zero", err)
			for _, invalid := range []any{-1, 512, 0.5, "0"} {
				file["mode"] = invalid
				reject("invalid mode", file)
			}
		}
		extra := maps.Clone(row)
		extra["extra"] = true
		reject("unknown field", extra)
		for i := 0; i < wire.NumField(); i++ {
			field := wire.Field(i)
			key := field.Tag.Get("json")
			value, found := row[key]
			if !found || (value == nil && field.Type.Kind() != reflect.Pointer) {
				t.Fatalf("invalid %s producer value for %s: %v", kind, key, value)
			}
			changed := maps.Clone(row)
			delete(changed, key)
			reject("missing "+key, changed)
			changed[key] = true
			reject("boolean "+key, changed)
			if value != nil {
				changed[key] = nil
				reject("null "+key, changed)
			}
		}
	}
	if !seen["file"] || !seen["directory"] || !seen["symlink"] {
		t.Fatalf("incomplete payload kinds in shared producer corpus: %v", seen)
	}
}

func TestSharedManifestSizeBoundariesAcceptOverOneMiBAndExactLimitOnly(t *testing.T) {
	corpus := filepath.Join(testutil.CheckoutRoot(t), "packaging/linux/manifest/testdata")
	raw := contractRead(t, filepath.Join(corpus, "x86_64.json"))
	padTo := func(size int) []byte {
		padded := make([]byte, size)
		copy(padded, raw)
		for i := len(raw); i < size; i++ {
			padded[i] = ' '
		}
		return padded
	}

	for _, acceptedSize := range []int{(1 << 20) + 1, pkgmanifest.MaxManifestBytes} {
		manifest, err := pkgmanifest.Read(bytes.NewReader(padTo(acceptedSize)))
		testutil.FailErr(t, "read padded manifest within 16 MiB limit", err)
		if manifest.Architecture != "x86_64" {
			t.Fatalf("architecture = %q, want x86_64", manifest.Architecture)
		}
	}

	if _, err := pkgmanifest.Read(bytes.NewReader(padTo(pkgmanifest.MaxManifestBytes + 1))); err == nil {
		t.Fatal("accepted manifest one byte over 16 MiB limit")
	}
}
