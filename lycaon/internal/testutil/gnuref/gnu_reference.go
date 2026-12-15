package gnuref

import (
	"context"
	"strconv"
	"strings"

	execpkg "github.com/lycaon/lycaon/internal/exec"
)

// ReferenceFamily is the package identity in the utility's version header.
type ReferenceFamily string

const (
	GNUCoreutils ReferenceFamily = "GNU coreutils"
	GNUSed       ReferenceFamily = "GNU sed"
	GNUFindutils ReferenceFamily = "GNU findutils"
	GNUDiffutils ReferenceFamily = "GNU diffutils"
)

// GNUReference resolves the installed GNU program, including distributions
// that prefix GNU tools to coexist with a different default implementation.
func GNUReference(ctx context.Context, name string, family ReferenceFamily, minMajor int) (string, bool) {
	for _, candidate := range []string{"g" + name, "gnu" + name, name, "/opt/homebrew/bin/g" + name, "/usr/local/bin/g" + name} {
		path, err := execpkg.LookPath(candidate)
		if err != nil {
			continue
		}
		out, _, code, err := execpkg.RunSeparate(ctx, path, []string{"--version"}, execpkg.ExecOpts{
			Launch:    execpkg.HostLaunch("gnu reference version probe"),
			NoTimeout: true,
		})
		if err != nil || code != 0 {
			continue
		}
		header, _, _ := strings.Cut(string(out), "\n")
		program, version, ok := strings.Cut(header, " ("+string(family)+") ")
		major, _, _ := strings.Cut(version, ".")
		value, err := strconv.Atoi(major)
		if ok && program != "" && err == nil && value >= minMajor {
			return path, true
		}
	}
	return "", false
}
