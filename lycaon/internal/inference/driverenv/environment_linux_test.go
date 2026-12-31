//go:build linux

package driverenv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadedVersionIsExactAndSupported(t *testing.T) {
	for _, input := range []string{"", "570.1", "580.1/driver", "580.1:injected", "580", "580.1 suffix", "580.1\n590.2"} {
		if _, err := loadedVersion([]byte(input)); err == nil {
			t.Fatalf("accepted version %q", input)
		}
	}
	for _, input := range []string{"580.178.04", "590.12"} {
		got, err := loadedVersion([]byte(input + "\n"))
		testutil.FailErr(t, "parse loaded version", err)
		if got != input {
			t.Fatalf("version = %q", got)
		}
	}
}

func TestReadLimitedAndCloseReportsReadAndCloseFailures(t *testing.T) {
	closeErr := errors.New("close failed")
	readErr := errors.New("read failed")
	for _, test := range []struct {
		name       string
		file       io.ReadCloser
		want       error
		wantOutput string
	}{
		{name: "success", file: readCloser{Reader: bytes.NewBufferString("value")}, wantOutput: "value"},
		{name: "close", file: readCloser{Reader: bytes.NewBufferString("value"), err: closeErr}, want: closeErr},
		{name: "read and close", file: readCloser{Reader: errorReader{readErr}, err: closeErr}, want: readErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := readLimitedAndClose(test.file, 10)
			if !errors.Is(err, test.want) {
				t.Fatalf("read error = %v, want %v", err, test.want)
			}
			if string(raw) != test.wantOutput {
				t.Fatalf("read output = %q, want %q", raw, test.wantOutput)
			}
			if test.name == "read and close" && !errors.Is(err, closeErr) {
				t.Fatalf("joined error = %v, missing close error", err)
			}
		})
	}
}

type readCloser struct {
	io.Reader
	err error
}

func (r readCloser) Close() error { return r.err }

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestExplicitDriverSelectionDoesNotCreateVendorEnvironment(t *testing.T) {
	root := configFixture(t, `{"format_version":1,"mesa_icds":["/nix/mesa.json"]}`)
	missingMarker := filepath.Join(t.TempDir(), "opengl-driver")
	for _, test := range []struct {
		name, current, alternate, want string
	}{
		{"current", "/custom/driver.json", "", ""},
		{"current_precedence", "/custom/driver.json", "/other/driver.json", ""},
		{"alternate", "", "/custom/driver.json", "VK_DRIVER_FILES=/custom/driver.json"},
		{"packaged_default", "/nix/mesa.json", "/custom/driver.json", "VK_DRIVER_FILES=/custom/driver.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("VK_DRIVER_FILES", test.current)
			t.Setenv("VK_ICD_FILENAMES", test.alternate)
			values, cleanup, err := prepare(root, missingMarker)
			testutil.FailErr(t, "preserve explicit driver selection", err)
			cleanup()
			if (test.want == "" && len(values) != 0) ||
				(test.want != "" && (len(values) != 1 || values[0] != test.want)) {
				t.Fatalf("driver environment = %v; want %q", values, test.want)
			}
		})
	}
	t.Run("opengl_driver_marker_present", func(t *testing.T) {
		presentMarker := t.TempDir()
		t.Setenv("VK_DRIVER_FILES", "")
		t.Setenv("VK_ICD_FILENAMES", "/custom/driver.json")
		values, cleanup, err := prepare(root, presentMarker)
		testutil.FailErr(t, "skip vendor environment when opengl-driver marker exists", err)
		cleanup()
		if len(values) != 0 {
			t.Fatalf("driver environment with present marker = %v; want empty", values)
		}
	})
}

func TestDriverTrustRejectsUserFilesAndLinks(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "driver.so")
	testutil.FailErr(t, "write untrusted library", os.WriteFile(file, []byte("not ELF"), 0o666))
	if err := trustedLibrary(file, "/", 0); err == nil {
		t.Fatal("accepted writable or invalid library")
	}
	link := filepath.Join(root, "link.so")
	testutil.FailErr(t, "create library link", os.Symlink(file, link))
	if err := trustedLibrary(link, "/", 0); err == nil {
		t.Fatal("accepted unresolved library link")
	}
	if err := trustedLibrary(filepath.Join(root, "missing"), "/", 0); err == nil {
		t.Fatal("accepted missing library")
	}
}

func TestVersionedDriverLibraryResolution(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "set trusted fixture root mode", os.Chmod(root, 0o700))
	directory := filepath.Join(root, "usr/lib")
	testutil.FailErr(t, "create system library fixture", os.MkdirAll(directory, 0o755))
	version := "580.178.04"
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(header[16:], 3)
	machine := uint16(62)
	if runtime.GOARCH == "arm64" {
		machine = 183
	}
	binary.LittleEndian.PutUint16(header[18:], machine)
	binary.LittleEndian.PutUint32(header[20:], 1)
	binary.LittleEndian.PutUint16(header[52:], 64)
	binary.LittleEndian.PutUint16(header[54:], 56)
	binary.LittleEndian.PutUint16(header[58:], 64)
	names := []string{"libnvidia-glsi", "libnvidia-gpucomp", "libnvidia-eglcore", "libnvidia-glvkspirv", "libnvidia-rtcore", "libcuda", "libEGL_nvidia"}
	for _, name := range names {
		testutil.FailErr(t, "write versioned ELF fixture", os.WriteFile(filepath.Join(directory, name+".so."+version), header, 0o644))
	}
	paths, err := nvidiaLibraries(version, root, uint32(os.Getuid()))
	testutil.FailErr(t, "resolve matching driver components", err)
	if len(paths) != 7 || paths[6] != filepath.Join(directory, "libEGL_nvidia.so."+version) {
		t.Fatalf("driver paths = %v", paths)
	}
	for _, name := range []string{"libnvidia-rtcore", "libcuda"} {
		path := filepath.Join(directory, name+".so."+version)
		testutil.FailErr(t, "remove required device component", os.Remove(path))
		if _, err := nvidiaLibraries(version, root, uint32(os.Getuid())); err == nil {
			t.Fatalf("accepted missing device component %s", name)
		}
		testutil.FailErr(t, "restore device component", os.WriteFile(path, header, 0o644))
	}
	if _, err := nvidiaLibraries("590.12", root, uint32(os.Getuid())); err == nil {
		t.Fatal("accepted mismatched driver version")
	}
	testutil.FailErr(t, "make library writable", os.Chmod(paths[0], 0o666))
	if _, err := nvidiaLibraries(version, root, uint32(os.Getuid())); err == nil {
		t.Fatal("accepted writable vendor library")
	}
	testutil.FailErr(t, "restore library mode", os.Chmod(paths[0], 0o644))
	header[18] = 0
	testutil.FailErr(t, "write incompatible ELF fixture", os.WriteFile(paths[0], header, 0o644))
	if _, err := nvidiaLibraries(version, root, uint32(os.Getuid())); err == nil {
		t.Fatal("accepted incompatible ELF machine")
	}
	if err := trustedLibrary("/outside/driver", root, uint32(os.Getuid())); err == nil {
		t.Fatal("accepted escaping library")
	}
}
