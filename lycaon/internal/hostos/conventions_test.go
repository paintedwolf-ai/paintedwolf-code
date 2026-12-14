package hostos

import (
	"io/fs"
	"reflect"
	"testing"
)

// The running platform and every Go target read the one declaration of their
// platform; an undeclared target reads the unsupported platform's.
func TestConventionsComeFromThePlatformDeclaration(t *testing.T) {
	if got := (Host{}).Conventions(); !reflect.DeepEqual(got, conventions[catalogPlatform]) {
		t.Fatalf("host conventions %+v, want %s's %+v", got, catalogPlatform, conventions[catalogPlatform])
	}
	for goos, platform := range targetPlatforms {
		if _, declared := conventions[platform]; !declared {
			t.Errorf("target %s maps to undeclared platform %q", goos, platform)
		}
		if got := TargetConventions(goos); !reflect.DeepEqual(got, conventions[platform]) {
			t.Errorf("target %s conventions %+v, want %+v", goos, got, conventions[platform])
		}
	}
	if got := TargetConventions("plan9"); !reflect.DeepEqual(got, conventions[CatalogUnsupported]) {
		t.Errorf("undeclared target conventions %+v", got)
	}
	if got := CatalogPlatform("plan9").Conventions(); !reflect.DeepEqual(got, conventions[CatalogUnsupported]) {
		t.Errorf("undeclared platform conventions %+v", got)
	}
}

// Mode checks apply permission bits exactly where the platform declares them.
func TestModeChecksFollowPermissionBits(t *testing.T) {
	for platform, c := range conventions {
		if c.Shell.Default == "" || c.Shell.CommandFlag == "" || c.Shell.Variable == "" || c.ArgumentBatchBytes <= 0 || c.PythonVenvBinDir == "" {
			t.Errorf("%s declares an incomplete convention: %+v", platform, c)
		}
		if got := c.ExecutableName("tool"); got != "tool"+c.ExecutableSuffix {
			t.Errorf("%s executable name %q", platform, got)
		}
		for mode := fs.FileMode(0); mode <= 0o777; mode++ {
			executable := !c.PermissionBits || mode&0o111 != 0
			writable := c.PermissionBits && mode&0o222 != 0
			if c.Executable(mode) != executable || c.Writable(mode) != writable {
				t.Fatalf("%s mode %o: executable %v writable %v", platform, mode, c.Executable(mode), c.Writable(mode))
			}
		}
	}
}

// A name is a declared platform exactly when a Go target maps to it; the
// unsupported platform and Go target names are not platform names.
func TestPlatformNamesComeFromTheTargetDeclaration(t *testing.T) {
	names := map[string]bool{string(CatalogUnsupported): false}
	for goos, platform := range targetPlatforms {
		names[string(platform)] = true
		if _, alsoPlatform := names[goos]; !alsoPlatform {
			names[goos] = false
		}
	}
	for name, want := range names {
		platform, got := PlatformNamed(name)
		if got != want || (got && string(platform) != name) {
			t.Errorf("PlatformNamed(%q) = %q, %v; want declared %v", name, platform, got, want)
		}
	}
	if got := len(Platforms()); got != len(targetPlatforms) {
		t.Fatalf("Platforms lists %d, want %d", got, len(targetPlatforms))
	}
}

func TestPythonVenvBinDirByTargetPlatform(t *testing.T) {
	cases := []struct {
		goos string
		want string
	}{
		{"darwin", "bin"},
		{"linux", "bin"},
		{"windows", "Scripts"},
		{"plan9", "bin"},
	}
	for _, tc := range cases {
		if got := TargetConventions(tc.goos).PythonVenvBinDir; got != tc.want {
			t.Errorf("TargetConventions(%q).PythonVenvBinDir = %q, want %q", tc.goos, got, tc.want)
		}
	}
}
