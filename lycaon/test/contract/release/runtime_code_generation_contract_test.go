package contract

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Shipped Go executables run under the hardened runtime with no
// executable-memory entitlement, so the kernel kills one the first time it
// executes generated machine code. These modules generate it.
var runtimeCodeGenerators = []string{
	"github.com/tetratelabs/wazero",
	"github.com/wasilibs/",
}

func TestShippedGoBinariesLinkNoRuntimeCodeGenerator(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	staged := stagedGoPackages(t, contractcheck.ReadRepoFile(t, root, "scripts/stage-engine.sh"))
	if len(staged) == 0 {
		t.Fatal("scripts/stage-engine.sh: no `go build ./cmd/...` invocations found — the extraction pattern is stale")
	}
	// Match the real build matrix in scripts/stage-engine.sh:
	// - darwin/arm64 builds all staged commands with CGO_ENABLED=1.
	// - linux/amd64 builds ./cmd/lycaon (sidecar) with CGO_ENABLED=1 and all
	//   other staged commands statically with CGO_ENABLED=0.
	type buildTarget struct {
		goos, goarch, cgo string
		packages          []string
	}
	var linuxStatic []string
	for _, pkg := range staged {
		if pkg != "./cmd/lycaon" {
			linuxStatic = append(linuxStatic, pkg)
		}
	}
	targets := []buildTarget{
		{goos: "darwin", goarch: "arm64", cgo: "1", packages: staged},
		{goos: "linux", goarch: "amd64", cgo: "1", packages: []string{"./cmd/lycaon"}},
		{goos: "linux", goarch: "amd64", cgo: "0", packages: linuxStatic},
	}
	for _, target := range targets {
		if len(target.packages) == 0 {
			continue
		}
		label := target.goos + "/" + target.goarch + " CGO_ENABLED=" + target.cgo
		present := strings.Fields(goList(t, root, target.goos, target.goarch, target.cgo, append([]string{"-e", "-f", "{{if .GoFiles}}{{.ImportPath}}{{end}}"}, target.packages...)...))
		if len(present) == 0 {
			t.Fatalf("%s: none of the staged commands %v build here", label, target.packages)
		}
		for pkg := range strings.SplitSeq(strings.TrimSpace(goList(t, root, target.goos, target.goarch, target.cgo, append([]string{"-deps"}, present...)...)), "\n") {
			// The native WASI bridge uses these packages for filesystem interfaces
			// and exit codes. The executor packages remain subject to the check.
			if pkg == "github.com/tetratelabs/wazero/experimental/sys" || pkg == "github.com/tetratelabs/wazero/sys" {
				continue
			}
			for _, generator := range runtimeCodeGenerators {
				if strings.HasPrefix(pkg, generator) {
					t.Errorf("%s release build links %s, which generates machine code at run time and is killed under the "+
						"hardened runtime; run that work natively, as the document core does", label, pkg)
				}
			}
		}
	}
}

func goList(t *testing.T, root, goos, goarch, cgo string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"list", "-tags=paintedwolf_release"}, args...)...)
	cmd.Dir = filepath.Join(root, "lycaon")
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED="+cgo)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list release dependencies for %s/%s CGO_ENABLED=%s: %v\n%s", goos, goarch, cgo, err, stderr.String())
	}
	return string(out)
}

var stagedGoPackagePattern = regexp.MustCompile(`go build\b[^\n]*\s(\./cmd/[\w.-]+)`)

// stagedGoPackages lists the command packages the engine staging script builds.
func stagedGoPackages(t *testing.T, script string) []string {
	t.Helper()
	var out []string
	for _, m := range stagedGoPackagePattern.FindAllStringSubmatch(script, -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return slices.Compact(out)
}
