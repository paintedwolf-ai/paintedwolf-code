package bundled

import "fmt"

// buildTarget is a platform the maintained opengrep build supports.
type buildTarget struct {
	Triple string
	GOOS   string
	GOARCH string
	// Release marks a platform with pinned prebuilt release artifacts.
	Release bool
}

// buildTargets is the one declared table of opengrep build platforms; staging,
// build identities and release manifests read it.
var buildTargets = []buildTarget{
	{Triple: "aarch64-apple-darwin", GOOS: "darwin", GOARCH: "arm64", Release: true},
	{Triple: "x86_64-apple-darwin", GOOS: "darwin", GOARCH: "amd64", Release: true},
	{Triple: "aarch64-unknown-linux-gnu", GOOS: "linux", GOARCH: "arm64", Release: true},
	{Triple: "x86_64-unknown-linux-gnu", GOOS: "linux", GOARCH: "amd64", Release: true},
	{Triple: "x86_64-pc-windows-msvc", GOOS: "windows", GOARCH: "amd64"},
}

func buildTargetFor(goos, goarch string) (buildTarget, bool) {
	for _, target := range buildTargets {
		if target.GOOS == goos && target.GOARCH == goarch {
			return target, true
		}
	}
	return buildTarget{}, false
}

// PlatformForTarget maps a declared target triple to its Go platform.
func PlatformForTarget(triple string) (string, string, error) {
	for _, target := range buildTargets {
		if target.Triple == triple {
			return target.GOOS, target.GOARCH, nil
		}
	}
	return "", "", fmt.Errorf("unsupported bundle target: %s", triple)
}
