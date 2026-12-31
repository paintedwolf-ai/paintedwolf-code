//go:build linux

package launchguard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pkgmanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func artifactEvidenceFixture(t *testing.T) (desktopArtifact, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "payload")
	testutil.FailErr(t, "artifact payload root", os.Mkdir(root, 0o755))
	var payload []pkgmanifest.PayloadEntry
	for _, name := range []string{"bin", "engine-root", "engine-root/schemas", "engine-root/schemas/oar"} {
		testutil.FailErr(t, "fixture directory", os.Mkdir(filepath.Join(root, name), 0o755))
		payload = append(payload, pkgmanifest.PayloadEntry{Path: name, Kind: "directory", Mode: 0o755})
	}
	var executables []pkgmanifest.Executable
	for _, name := range []string{"bin/painted-wolf-code", "bin/pw", "bin/pw-logs", "bin/pw-vault-identity", "engine-root/schemas/oar/oar.schema.json"} {
		raw := []byte("artifact inventory fixture " + name)
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		size := int64(len(raw))
		testutil.FailErr(t, "fixture file", os.WriteFile(filepath.Join(root, name), raw, 0o555))
		payload = append(payload, pkgmanifest.PayloadEntry{Path: name, Kind: "file", Mode: 0o555, SHA256: &digest, Size: &size})
		executables = append(executables, pkgmanifest.Executable{Path: filepath.Join("/opt/painted-wolf-code", name), SHA256: digest, Size: size})
	}
	write := func(name string, value any) (string, string) {
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "fixture JSON", err)
		path := filepath.Join(dir, name)
		if name == "manifest.json" {
			path = filepath.Join(root, name)
		}
		testutil.FailErr(t, "fixture evidence", os.WriteFile(path, raw, 0o644))
		sum := sha256.Sum256(raw)
		return path, hex.EncodeToString(sum[:])
	}
	_, manifestHash := write("manifest.json", pkgmanifest.Manifest{FormatVersion: pkgmanifest.FormatVersion, Package: "painted-wolf-code", Version: "1.0.3", Architecture: fixtureArchitecture(t), InstallRoot: "/opt/painted-wolf-code", Executables: executables, Payload: payload})
	job, jobHash := write("job.json", map[string]any{"job_id": "own-build", "arguments": []string{"den:bundle"}})
	result, resultHash := write("result.json", map[string]any{"job_id": "own-build", "state": "completed", "exit_code": 0})
	tree := strings.Repeat("a", 40)
	return desktopArtifact{LibraryRoots: []string{"/usr/lib"}, Version: 1, Root: root, SourceCommit: strings.Repeat("b", 40), SourceTree: tree, BeforeTree: tree, AfterTree: tree, ManifestSHA256: manifestHash, PreparationJob: job, PreparationJobSHA256: jobHash, PreparationResult: result, PreparationResultSHA256: resultHash}, filepath.Join(dir, "artifact.json")
}

func TestDesktopArtifactRequiresCompleteSameSourceSuccessfulPreparation(t *testing.T) {
	artifact, path := artifactEvidenceFixture(t)
	write := func(value desktopArtifact) {
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "artifact encoding", err)
		testutil.FailErr(t, "artifact input", os.WriteFile(path, raw, 0o644))
	}
	write(artifact)
	if _, _, err := loadDesktopArtifact(path, artifact.SourceTree); err != nil {
		t.Fatalf("valid inventory/provenance fixture refused: %v", err)
	}
	roots32 := make([]string, 32)
	for i := range roots32 {
		roots32[i] = fmt.Sprintf("/usr/lib/root-%02d", i)
	}
	atCap := artifact
	atCap.LibraryRoots = roots32
	write(atCap)
	if _, _, err := loadDesktopArtifact(path, artifact.SourceTree); err != nil {
		t.Fatalf("32 valid library roots refused: %v", err)
	}
	roots33 := append(append([]string(nil), roots32...), "/usr/lib/root-32")

	writeEvidence := func(name string, value any) (string, string) {
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "mutated "+name+" JSON", err)
		p := filepath.Join(t.TempDir(), name)
		testutil.FailErr(t, "mutated "+name+" write", os.WriteFile(p, raw, 0o644))
		sum := sha256.Sum256(raw)
		return p, hex.EncodeToString(sum[:])
	}

	for _, tc := range []struct {
		name   string
		mutate func(*desktopArtifact)
	}{
		{"empty library roots", func(a *desktopArtifact) { a.LibraryRoots = nil }},
		{"root library path", func(a *desktopArtifact) { a.LibraryRoots = []string{"/"} }},
		{"relative library path", func(a *desktopArtifact) { a.LibraryRoots = []string{"relative"} }},
		{"unclean library path", func(a *desktopArtifact) { a.LibraryRoots = []string{"/usr/lib/../lib"} }},
		{"duplicate library path", func(a *desktopArtifact) { a.LibraryRoots = []string{"/usr/lib", "/usr/lib"} }},
		{"33 valid library roots", func(a *desktopArtifact) { a.LibraryRoots = roots33 }},
		{"wrong version", func(a *desktopArtifact) { a.Version = 2 }},
		{"wrong source tree", func(a *desktopArtifact) { a.SourceTree = strings.Repeat("c", 40) }},
		{"wrong before tree", func(a *desktopArtifact) { a.BeforeTree = strings.Repeat("c", 40) }},
		{"wrong after tree", func(a *desktopArtifact) { a.AfterTree = strings.Repeat("c", 40) }},
		{"result hash mismatch", func(a *desktopArtifact) { a.PreparationResultSHA256 = strings.Repeat("0", 64) }},
		{"job hash mismatch", func(a *desktopArtifact) { a.PreparationJobSHA256 = strings.Repeat("0", 64) }},
		{"manifest hash mismatch", func(a *desktopArtifact) { a.ManifestSHA256 = strings.Repeat("0", 64) }},
		{"relative root", func(a *desktopArtifact) { a.Root = "relative" }},
		{"hash-valid non-zero exit_code", func(a *desktopArtifact) {
			a.PreparationResult, a.PreparationResultSHA256 = writeEvidence("result.json", map[string]any{"job_id": "own-build", "state": "completed", "exit_code": 1})
		}},
		{"hash-valid missing exit_code", func(a *desktopArtifact) {
			a.PreparationResult, a.PreparationResultSHA256 = writeEvidence("result.json", map[string]any{"job_id": "own-build", "state": "completed"})
		}},
		{"hash-valid non-completed state", func(a *desktopArtifact) {
			a.PreparationResult, a.PreparationResultSHA256 = writeEvidence("result.json", map[string]any{"job_id": "own-build", "state": "failed", "exit_code": 0})
		}},
		{"hash-valid empty result job_id", func(a *desktopArtifact) {
			a.PreparationResult, a.PreparationResultSHA256 = writeEvidence("result.json", map[string]any{"job_id": "", "state": "completed", "exit_code": 0})
		}},
		{"hash-valid foreign job_id", func(a *desktopArtifact) {
			a.PreparationJob, a.PreparationJobSHA256 = writeEvidence("job.json", map[string]any{"job_id": "foreign-build", "arguments": []string{"den:bundle"}})
		}},
		{"hash-valid wrong target argument", func(a *desktopArtifact) {
			a.PreparationJob, a.PreparationJobSHA256 = writeEvidence("job.json", map[string]any{"job_id": "own-build", "arguments": []string{"check-fast"}})
		}},
		{"hash-valid empty job arguments", func(a *desktopArtifact) {
			a.PreparationJob, a.PreparationJobSHA256 = writeEvidence("job.json", map[string]any{"job_id": "own-build", "arguments": []string{}})
		}},
	} {
		invalid := artifact
		tc.mutate(&invalid)
		write(invalid)
		if _, _, err := loadDesktopArtifact(path, artifact.SourceTree); err == nil {
			t.Fatalf("invalid artifact evidence (%s) accepted", tc.name)
		}
	}
	write(artifact)
	testutil.FailErr(t, "tamper staged payload", os.Chmod(filepath.Join(artifact.Root, "bin/pw"), 0o755))
	if _, _, err := loadDesktopArtifact(path, artifact.SourceTree); err == nil {
		t.Fatal("changed payload accepted despite manifest hashes")
	}
	if _, _, err := loadDesktopArtifact(filepath.Join(t.TempDir(), "missing"), artifact.SourceTree); err == nil {
		t.Fatal("missing explicit artifact accepted")
	}
}

func TestRealDesktopSelectionRefusesMissingArtifactWithoutRunningTheGoLeg(t *testing.T) {
	command := exec.Command("bash", filepath.Join("..", "..", "..", "scripts", "test-confine-linux.sh"), "launch-desktop")
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "PW_LAUNCH_DESKTOP_ARTIFACT=") {
			command.Env = append(command.Env, value)
		}
	}
	output, err := command.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 2 || !strings.Contains(string(output), "unverified: launch-desktop requires") {
		t.Fatalf("missing real-desktop input did not refuse qualification: %v\n%s", err, output)
	}
}

func fixtureArchitecture(t *testing.T) string {
	t.Helper()
	arch, err := releaseFixtureArchitecture()
	testutil.FailErr(t, "read release architecture", err)
	return arch
}

func releaseFixtureArchitecture() (string, error) {
	path := filepath.Join("..", "..", "..", "packaging", "release-platforms.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var catalog struct {
		Platforms []struct {
			OperatingSystem string `json:"goos"`
			GoArch          string `json:"goarch"`
			ArtifactArch    string `json:"artifact_arch"`
		} `json:"platforms"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return "", err
	}
	for _, platform := range catalog.Platforms {
		if platform.OperatingSystem == runtime.GOOS && platform.GoArch == runtime.GOARCH && platform.ArtifactArch != "" {
			return platform.ArtifactArch, nil
		}
	}
	return "", fmt.Errorf("release catalog has no architecture for %s/%s", runtime.GOOS, runtime.GOARCH)
}
