//go:build linux

package driverenv

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

var versionPattern = regexp.MustCompile(`^[0-9]{3}\.[0-9]{1,3}(\.[0-9]{1,3})?$`)

// Prepare returns child-only variables and cleanup to retain until the child exits.
func Prepare(root string) ([]string, func(), error) {
	return prepare(root, "/run/opengl-driver")
}

func prepare(root, openglDriverMarker string) ([]string, func(), error) {
	noop := func() {}
	config, err := readConfiguration(root)
	if err != nil || config == nil {
		return nil, noop, err
	}
	if openglDriverMarker != "" {
		if _, err := os.Stat(openglDriverMarker); err == nil {
			return nil, noop, nil
		}
	}
	defaults := strings.Join(config.MesaICDs, ":")
	if explicit := os.Getenv("VK_DRIVER_FILES"); explicit != "" && explicit != defaults {
		return nil, noop, nil
	}
	if explicit := os.Getenv("VK_ICD_FILENAMES"); explicit != "" {
		return []string{"VK_DRIVER_FILES=" + explicit}, noop, nil
	}
	file, err := os.Open("/sys/module/nvidia/version")
	if os.IsNotExist(err) {
		return environment(*config, nil, "")
	}
	if err != nil {
		return nil, noop, err
	}
	raw, err := readLimitedAndClose(file, 128)
	if err != nil {
		return nil, noop, err
	}
	version, err := loadedVersion(raw)
	if err != nil {
		return nil, noop, err
	}
	libraries, err := nvidiaLibraries(version, "/", 0)
	if err != nil {
		return nil, noop, err
	}
	apiVersion, err := nvidiaAPIVersion("/", 0)
	if err != nil {
		return nil, noop, err
	}
	return environment(*config, libraries, apiVersion)
}

func loadedVersion(raw []byte) (string, error) {
	version := strings.TrimSpace(string(raw))
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("invalid loaded NVIDIA driver version")
	}
	major, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if major < 580 {
		return "", fmt.Errorf("included inference requires NVIDIA driver 580 or newer")
	}
	return version, nil
}

func nvidiaLibraries(version, root string, uid uint32) ([]string, error) {
	var directories []string
	switch runtime.GOARCH {
	case "amd64":
		directories = []string{"/usr/lib/x86_64-linux-gnu", "/lib/x86_64-linux-gnu"}
	case "arm64":
		directories = []string{"/usr/lib/aarch64-linux-gnu", "/lib/aarch64-linux-gnu"}
	default:
		return nil, fmt.Errorf("unsupported NVIDIA userspace architecture")
	}
	directories = append(directories, "/usr/lib64", "/usr/lib", "/lib64", "/lib")
	// Preload driver components opened by name during Vulkan device creation.
	names := []string{"libnvidia-glsi", "libnvidia-gpucomp", "libnvidia-eglcore", "libnvidia-glvkspirv", "libnvidia-rtcore", "libcuda", "libEGL_nvidia"}
	var paths []string
	for _, name := range names {
		leaf := name + ".so." + version
		var selected string
		for _, directory := range directories {
			path, err := filepath.EvalSymlinks(filepath.Join(root, strings.TrimPrefix(directory, "/"), leaf))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if filepath.Base(path) != leaf {
				return nil, fmt.Errorf("NVIDIA library version differs from loaded driver")
			}
			if err := trustedLibrary(path, root, uid); err != nil {
				return nil, err
			}
			selected = path
			break
		}
		if selected == "" {
			return nil, fmt.Errorf("NVIDIA driver component is missing: %s", leaf)
		}
		paths = append(paths, selected)
	}
	return paths, nil
}

func trustedLibrary(path, root string, uid uint32) (result error) {
	if strings.ContainsAny(path, ": \t\n\r") {
		return fmt.Errorf("NVIDIA library path cannot be represented in the loader environment")
	}
	if err := systemOwnedFile(path, root, uid); err != nil {
		return err
	}
	library, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, library.Close()) }()
	machine := elf.EM_X86_64
	if runtime.GOARCH == "arm64" {
		machine = elf.EM_AARCH64
	}
	if library.Class != elf.ELFCLASS64 || library.Machine != machine || library.Type != elf.ET_DYN {
		return fmt.Errorf("NVIDIA library has an incompatible ELF architecture")
	}
	return nil
}

func readLimitedAndClose(file io.ReadCloser, limit int64) ([]byte, error) {
	raw, readErr := io.ReadAll(io.LimitReader(file, limit))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return raw, nil
}

func systemOwnedFile(path, root string, uid uint32) error {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("NVIDIA library escapes its system root")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != uid || info.Mode().Perm()&0o022 != 0 ||
			(current == path && !info.Mode().IsRegular()) || (current != path && !info.IsDir()) {
			return fmt.Errorf("NVIDIA library path is not system-owned: %s", current)
		}
		if current == root {
			break
		}
	}
	return nil
}
