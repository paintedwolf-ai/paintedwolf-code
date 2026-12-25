// Package launchverify proves that a running process is one of the installed
// Painted Wolf Code executables, and that its parent is the installed desktop
// app, from the process filesystem and the peer's running package generation.
package launchverify

import (
	"encoding/hex"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/pkgmanifest"
)

// Executable roles, named for refusals.
const (
	RoleEngine     = "pw"
	RoleDesktopApp = "painted-wolf-code"
)

// roleBinDir holds each role's executable, named for its role, under an
// install root.
const roleBinDir = "bin"

// Installed paths the package manifest lists for each role under the default root.
const (
	EnginePath     = DefaultInstallRoot + "/" + roleBinDir + "/" + RoleEngine
	DesktopAppPath = DefaultInstallRoot + "/" + roleBinDir + "/" + RoleDesktopApp
)

// RoleRelativePath is a role's executable relative to an install root, or ""
// for an undeclared role.
func RoleRelativePath(role string) string {
	switch role {
	case RoleEngine, RoleDesktopApp:
		return roleBinDir + "/" + role
	default:
		return ""
	}
}

func rolePath(manifest *pkgmanifest.Manifest, role string) string {
	rel := RoleRelativePath(role)
	if rel == "" {
		return ""
	}
	root := DefaultInstallRoot
	if manifest != nil && manifest.InstallRoot != "" {
		root = manifest.InstallRoot
	}
	return filepath.Join(root, rel)
}

// expected returns the digest and size the manifest records for role.
func expected(manifest *pkgmanifest.Manifest, role string) ([]byte, int64, bool) {
	if manifest == nil {
		return nil, 0, false
	}
	entry, ok := manifest.Lookup(rolePath(manifest, role))
	if !ok {
		return nil, 0, false
	}
	sum, err := hex.DecodeString(entry.SHA256)
	if err != nil {
		return nil, 0, false
	}
	return sum, entry.Size, true
}
