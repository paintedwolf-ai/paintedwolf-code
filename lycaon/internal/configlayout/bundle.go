package configlayout

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/hostos"
)

// SiblingExecutable locates an executable shipped beside the host: the outer
// app's Contents/MacOS in an app bundle install, the host's own directory
// otherwise. It is "" when none is installed there.
func SiblingExecutable(name string) string {
	host, err := os.Executable()
	if err != nil {
		return ""
	}
	return siblingExecutable(host, name, HostInstall(), hostos.Host{}.Conventions())
}

func siblingExecutable(host, name string, install Install, conventions hostos.Conventions) string {
	real, err := filepath.EvalSymlinks(host)
	if err != nil {
		real = host
	}
	dir := filepath.Dir(real)
	if install.AppBundle {
		if contents := MacOSAppContents(real); contents != "" {
			dir = filepath.Join(contents, "MacOS")
		}
	}
	path := filepath.Join(dir, conventions.ExecutableName(name))
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || !conventions.Executable(st.Mode()) {
		return ""
	}
	return path
}

// MacOSAppContents locates the outer app from its credential-owning helper,
// including launches through the installed CLI symlink.
func MacOSAppContents(executable string) string {
	real, err := filepath.EvalSymlinks(executable)
	if err != nil || !filepath.IsAbs(real) {
		return ""
	}
	const suffix = "/Contents/Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw"
	real = filepath.ToSlash(real)
	if !strings.HasSuffix(real, suffix) {
		return ""
	}
	return filepath.FromSlash(strings.TrimSuffix(real, suffix) + "/Contents")
}

// LinuxInstallRoot is where the native package installs the host.
const LinuxInstallRoot = "/opt/painted-wolf-code"

// LinuxEngineRootDirName is the payload directory under the install root.
const LinuxEngineRootDirName = "engine-root"

func engineRootForExecutable(executable string, install Install) string {
	if install.AppBundle {
		if contents := MacOSAppContents(executable); contents != "" {
			return filepath.Join(contents, "Resources", "engine-root")
		}
	}
	if install.PackageRoot != "" {
		return linuxEngineRootForExecutable(executable, install.PackageRoot)
	}
	return ""
}

// linuxEngineRootForExecutable recognises a host launched from the package's
// bin directory, including through a symlink on PATH.
func linuxEngineRootForExecutable(executable, installRoot string) string {
	real, err := filepath.EvalSymlinks(executable)
	if err != nil || !filepath.IsAbs(real) {
		return ""
	}
	binDir := filepath.Join(filepath.Clean(installRoot), "bin") + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(real), binDir) {
		return ""
	}
	return filepath.Join(filepath.Clean(installRoot), LinuxEngineRootDirName)
}
