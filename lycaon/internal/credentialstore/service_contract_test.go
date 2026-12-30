package credentialstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShippedEngineEnablesReleaseCredentialBuild(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "stage-engine.sh"))
	testutil.FailErr(t, "read stage-engine.sh", err)

	var (
		setsReleaseFlag bool
		initBuildArgsAt = -1
		inReleaseIf     bool
		addsReleaseTag  = -1
		buildsLycaon    = -1
		buildsIdentity  = -1
	)
	for i, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "--release)") && strings.Contains(line, "RELEASE_BUILD=1") {
			setsReleaseFlag = true
		}
		if strings.HasPrefix(line, "BUILD_ARGS=(") {
			initBuildArgsAt = i
		}
		if strings.HasPrefix(line, `if [[ "${RELEASE_BUILD}" == "1" ]]`) {
			inReleaseIf = true
			continue
		}
		if inReleaseIf {
			if line == "fi" {
				inReleaseIf = false
				continue
			}
			if line == "BUILD_ARGS+=(-tags=paintedwolf_release)" {
				addsReleaseTag = i
			}
		}
		if strings.Contains(line, `go build "${BUILD_ARGS[@]}"`) && strings.HasSuffix(line, "./cmd/lycaon") {
			buildsLycaon = i
		}
		if strings.Contains(line, `go build "${BUILD_ARGS[@]}"`) && strings.HasSuffix(line, "./cmd/pw-vault-identity") {
			buildsIdentity = i
		}
	}

	if !setsReleaseFlag {
		t.Fatal("stage-engine.sh does not set RELEASE_BUILD=1 for --release")
	}
	if initBuildArgsAt < 0 || addsReleaseTag < 0 || addsReleaseTag <= initBuildArgsAt {
		t.Fatalf("stage-engine.sh does not append -tags=paintedwolf_release inside the active RELEASE_BUILD block (init=%d tag=%d)", initBuildArgsAt, addsReleaseTag)
	}
	if buildsLycaon <= addsReleaseTag {
		t.Fatalf("stage-engine.sh does not build ./cmd/lycaon with BUILD_ARGS after adding paintedwolf_release (tag=%d build=%d)", addsReleaseTag, buildsLycaon)
	}
	if buildsIdentity <= addsReleaseTag {
		t.Fatalf("stage-engine.sh does not build ./cmd/pw-vault-identity with BUILD_ARGS after adding paintedwolf_release (tag=%d build=%d)", addsReleaseTag, buildsIdentity)
	}
}
