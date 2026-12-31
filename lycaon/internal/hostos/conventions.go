package hostos

import (
	"io/fs"
	"maps"
	"slices"
)

// Conventions are a platform's file, process and keyboard conventions. They
// are declared here for every platform, so the host can check another
// target's artifacts and tests can inject any platform's facts; callers read
// them instead of comparing operating-system names.
type Conventions struct {
	// ExecutableSuffix ends an executable's file name.
	ExecutableSuffix string
	// DriveLetters is true where file paths use Windows-style drive letters
	// (e.g., C:\...) and file:// URLs carry a leading slash before the drive.
	DriveLetters bool
	// PermissionBits is true where POSIX mode bits decide whether a file may
	// be executed or written; false where access control lists decide.
	PermissionBits bool
	// ArgumentBatchBytes bounds the operand bytes one launch carries, leaving
	// room for the program's own options and quoting.
	ArgumentBatchBytes int
	// Shell runs one command line.
	Shell Shell
	// ShortcutModifier is the modifier of application shortcuts.
	ShortcutModifier Modifier
	// TextEditingCommands is true where a text field runs a named editing
	// command, not the raw key, for common key chords.
	TextEditingCommands bool
	// CRLFLineEndings is true where line-delimited text streams use CRLF
	// endings and a trailing CR is trimmed before line matching.
	CRLFLineEndings bool
}

// Shell names the platform's command interpreter.
type Shell struct {
	// Variable is the environment variable naming the person's interpreter.
	Variable string
	// Default is the interpreter when Variable is unset.
	Default string
	// CommandFlag precedes the command line.
	CommandFlag string
}

// Modifier is a keyboard modifier key.
type Modifier string

const (
	ModifierControl Modifier = "control"
	ModifierMeta    Modifier = "meta"
)

var posixShell = Shell{Variable: "SHELL", Default: "/bin/sh", CommandFlag: "-c"}

// unixConventions are POSIX conventions. A platform without its own
// declaration keeps them, because their permission checks are the strict case.
var unixConventions = Conventions{
	PermissionBits:     true,
	ArgumentBatchBytes: 128 << 10,
	Shell:              posixShell,
	ShortcutModifier:   ModifierControl,
}

var conventions = map[CatalogPlatform]Conventions{
	CatalogMacOS: {
		PermissionBits:      true,
		ArgumentBatchBytes:  128 << 10,
		Shell:               posixShell,
		ShortcutModifier:    ModifierMeta,
		TextEditingCommands: true,
	},
	CatalogLinux:       unixConventions,
	CatalogUnsupported: unixConventions,
	CatalogWindows: {
		ExecutableSuffix: ".exe",
		DriveLetters:     true,
		// A command line holds 32,767 UTF-16 units; quoting and expansion
		// take the rest.
		ArgumentBatchBytes: 8 << 10,
		Shell:              Shell{Variable: "ComSpec", Default: "cmd.exe", CommandFlag: "/C"},
		ShortcutModifier:   ModifierControl,
		CRLFLineEndings:    true,
	},
}

// targetPlatforms maps Go target operating systems to declared platforms.
var targetPlatforms = map[string]CatalogPlatform{
	"darwin":  CatalogMacOS,
	"linux":   CatalogLinux,
	"windows": CatalogWindows,
}

// Platforms lists the declared platforms in a stable order.
func Platforms() []CatalogPlatform {
	return slices.Sorted(maps.Values(targetPlatforms))
}

// PlatformNamed reports the declared platform a catalog or contribution names.
func PlatformNamed(name string) (CatalogPlatform, bool) {
	platform := CatalogPlatform(name)
	return platform, slices.Contains(Platforms(), platform)
}

// Conventions reports the running platform's conventions.
func (Host) Conventions() Conventions { return catalogPlatform.Conventions() }

// TargetConventions reports the conventions of a Go target operating system,
// for artifacts built for a platform other than the running one. A target
// without a declared platform has the unsupported platform's conventions.
func TargetConventions(goos string) Conventions {
	return targetPlatforms[goos].Conventions()
}

// Conventions reports a declared platform's conventions; an undeclared
// platform has the unsupported platform's.
func (p CatalogPlatform) Conventions() Conventions {
	if declared, ok := conventions[p]; ok {
		return declared
	}
	return conventions[CatalogUnsupported]
}

// ExecutableName is the file name of the executable called name.
func (c Conventions) ExecutableName(name string) string { return name + c.ExecutableSuffix }

// Executable reports whether mode lets a file run. Without permission bits
// every file may.
func (c Conventions) Executable(mode fs.FileMode) bool {
	return !c.PermissionBits || mode.Perm()&0o111 != 0
}

// Writable reports whether mode grants anyone write access. Without
// permission bits the mode grants nothing.
func (c Conventions) Writable(mode fs.FileMode) bool {
	return c.PermissionBits && mode.Perm()&0o222 != 0
}
