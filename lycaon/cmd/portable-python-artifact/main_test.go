package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
)

func makeTarGz(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data))}); err != nil {
		testutil.FailErr(t, "tw.WriteHeader failed", err)
	}
	if _, err := tw.Write(data); err != nil {
		testutil.FailErr(t, "tw.Write failed", err)
	}
	if err := tw.Close(); err != nil {
		testutil.FailErr(t, "tw.Close failed", err)
	}
	if err := gz.Close(); err != nil {
		testutil.FailErr(t, "gz.Close failed", err)
	}
	return buf.Bytes()
}

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestPortablePythonArtifactCLIRoundTrip(t *testing.T) {
	dir := t.TempDir()
	darwinLib := []byte("cli-test-darwin-dylib")
	linuxLib := []byte("cli-test-linux-so")
	darwinArc := makeTarGz(t, "libpw_cpython_wasi.dylib", darwinLib)
	linuxArc := makeTarGz(t, "libpw_cpython_wasi.so", linuxLib)

	if err := os.WriteFile(filepath.Join(dir, "darwin.tar.gz"), darwinArc, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "linux.tar.gz"), linuxArc, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	commit := "914f9f69fa94f5f2d84182808d4f989b74f070b9"
	var desc pythonruntime.EngineReleaseDescriptor
	desc.SchemaVersion = pythonruntime.EngineReleaseDescriptorSchemaVersion
	desc.EngineTag = "pw-cpython-wasi-engine-v0.1.0"
	desc.SourceCommit = commit
	const reviewedLicense = "PSF-2.0 AND Apache-2.0"
	desc.ABIVersion = pythonruntime.ExpectedNativeEngineABIVersion
	desc.ABIHeaderSHA256 = pythonruntime.ExpectedNativeEngineABIHeaderSHA256
	desc.CPython.Version = "3.12.0"
	desc.CPython.WasmSHA256 = "5ce0cbeb843e6e5abf2d50c7158002e8333c26a40fbe27a7a52e66ee48cf64a8"
	desc.Metering.MeteredWasmSHA256 = "774a08a7863c1dee1b2f21bb80fb9964f0dd5dc27bdf2294bdd8a11934e893c6"
	desc.ImportInventory.Count = pythonruntime.ExpectedNativeEngineImportCount
	desc.ImportInventory.SHA256 = pythonruntime.ExpectedNativeEngineImportInventorySHA256
	desc.Artifacts = map[string]pythonruntime.EngineReleaseDescriptorArtifact{
		"darwin-arm64": {
			Platform:         "darwin-arm64",
			ArchiveName:      "darwin.tar.gz",
			ArchiveSHA256:    sumHex(darwinArc),
			LibraryName:      "libpw_cpython_wasi.dylib",
			LibrarySHA256:    sumHex(darwinLib),
			LibraryBytes:     int64(len(darwinLib)),
			CodesignHardened: true,
			JITEntitlements:  []string{},
		},
		"linux-amd64": {
			Platform:         "linux-amd64",
			ArchiveName:      "linux.tar.gz",
			ArchiveSHA256:    sumHex(linuxArc),
			LibraryName:      "libpw_cpython_wasi.so",
			LibrarySHA256:    sumHex(linuxLib),
			LibraryBytes:     int64(len(linuxLib)),
			CodesignHardened: false,
			JITEntitlements:  []string{},
		},
	}

	raw, err := json.MarshalIndent(desc, "", "  ")
	testutil.FailErr(t, "json.MarshalIndent failed", err)
	descPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(descPath, raw, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	manifestPath := filepath.Join(dir, "bundled-manifest.yaml")
	cacheDir := filepath.Join(dir, "cache")
	stageRoot := filepath.Join(dir, "engine-root")

	if err := run([]string{
		"-mode", "select",
		"-manifest", manifestPath,
		"-descriptor", descPath,
		"-tag", desc.EngineTag,
		"-expected-commit", commit,
		"-license", reviewedLicense,
	}); err != nil {
		t.Fatalf("select failed: %v", err)
	}

	selected, err := pythonruntime.LoadBundledEngineManifestFile(manifestPath)
	testutil.FailErr(t, "reload selected release", err)
	if selected.Engine.License != reviewedLicense || selected.Selection == nil || !selected.Selection.LicenseFromSelector || selected.Selection.DescriptorSHA256 != sumHex(raw) {
		t.Fatalf("release license or descriptor provenance lost: %+v", selected)
	}

	identities := make(map[string]string, 2)
	for _, tc := range []struct {
		target string
		goos   string
		goarch string
	}{
		{target: "aarch64-apple-darwin", goos: "darwin", goarch: "arm64"},
		{target: "x86_64-unknown-linux-gnu", goos: "linux", goarch: "amd64"},
	} {
		if err := run([]string{"-mode", "resolve", "-manifest", manifestPath, "-cache-dir", cacheDir, "-target", tc.target}); err != nil {
			t.Fatalf("resolve(%s) failed: %v", tc.target, err)
		}
		if err := run([]string{"-mode", "stage", "-manifest", manifestPath, "-cache-dir", cacheDir, "-root", stageRoot, "-target", tc.target}); err != nil {
			t.Fatalf("stage(%s) failed: %v", tc.target, err)
		}
		if err := run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", stageRoot, "-target", tc.target}); err != nil {
			t.Fatalf("verify(%s) failed: %v", tc.target, err)
		}
		var out bytes.Buffer
		if err := runWithOutput([]string{"-mode", "identity", "-manifest", manifestPath, "-target", tc.target}, &out); err != nil {
			t.Fatalf("identity(%s) failed: %v", tc.target, err)
		}
		printed := strings.TrimSpace(out.String())
		if printed == "" {
			t.Fatalf("identity(%s) printed empty output", tc.target)
		}
		wantIdentity, err := selected.EncodedBuildIdentity(tc.goos, tc.goarch)
		testutil.FailErr(t, "encode expected identity for "+tc.target, err)
		if printed != wantIdentity {
			t.Fatalf("identity(%s) = %q, want %q", tc.target, printed, wantIdentity)
		}
		if err := run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", stageRoot, "-target", tc.target, "-build-identity", printed}); err != nil {
			t.Fatalf("verify(%s) rejected its own printed identity: %v", tc.target, err)
		}
		identities[tc.target] = printed
	}
	if identities["aarch64-apple-darwin"] == identities["x86_64-unknown-linux-gnu"] {
		t.Fatalf("distinct targets printed identical build identities: %q", identities["aarch64-apple-darwin"])
	}
	if err := run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", stageRoot, "-target", "aarch64-apple-darwin", "-build-identity", identities["x86_64-unknown-linux-gnu"]}); err == nil {
		t.Fatalf("verify(aarch64-apple-darwin) accepted linux build identity")
	}
}

func TestPortablePythonArtifactInstalledBundle(t *testing.T) {
	source := os.Getenv(configlayout.EnvEngineRoot)
	image, engine := pythonruntime.StagedImageDir(source), pythonruntime.StagedEngineDir(source)
	_, err := os.Stat(filepath.Join(image, "image-manifest.json"))
	if source == "" || os.IsNotExist(err) {
		image, engine = bundledpython.ImageDir(t), bundledpython.EngineDir(t)
		_, err = os.Stat(filepath.Join(image, "image-manifest.json"))
	}
	testutil.FailErr(t, "locate staged image", err)
	stage := t.TempDir()
	testutil.FailErr(t, "stage the installed Python image",
		run([]string{"-mode", "stage-image", "-image-source", image, "-root", stage}))
	testutil.FailErr(t, "verify the installed Python image",
		run([]string{"-mode", "verify-image", "-root", stage}))
	bundle := t.TempDir()
	testutil.FailErr(t, "stage the installed Python engine and image",
		run([]string{"-mode", "stage-bundle", "-image-source", image, "-cache-dir", engine, "-root", bundle}))
	testutil.FailErr(t, "verify the staged Python bundle",
		run([]string{"-mode", "verify-bundle", "-root", bundle}))
	m, err := pythonruntime.LoadBundledEngineManifest()
	testutil.FailErr(t, "load bundled manifest", err)
	id, err := m.EncodedBuildIdentity(runtime.GOOS, runtime.GOARCH)
	testutil.FailErr(t, "encode build identity", err)
	testutil.FailErr(t, "verify staged bundle with stamped build identity",
		run([]string{"-mode", "verify-bundle", "-root", bundle, "-build-identity", id}))
	stagedImage := filepath.Join(bundle, "portable-python", "image")
	stagedEngine := filepath.Join(bundle, "portable-python", "engine")
	testutil.FailErr(t, "verify staged bundle by explicit image and engine directories",
		run([]string{"-mode", "verify-bundle", "-image-dir", stagedImage, "-engine-dir", stagedEngine}))
	if err := run([]string{"-mode", "verify-bundle", "-image-dir", stagedEngine, "-engine-dir", stagedImage}); err == nil {
		t.Fatalf("expected swapped -image-dir / -engine-dir to fail verification")
	}
}

func TestVerifyModeWithBuildIdentityRejectsEngineTagMismatch(t *testing.T) {
	baseManifest, err := pythonruntime.LoadBundledEngineManifest()
	testutil.FailErr(t, "load bundled manifest", err)

	stubLib := []byte("fake-elf-so-payload")
	libHash := sha256.Sum256(stubLib)
	libHex := hex.EncodeToString(libHash[:])
	baseCommit := "6a55cbd00d0b5137e64046b1fe7b40093819f818"
	linuxCommit := "9a3e544bc6ecd69bae8acebb0b42dbc8de774cc8"

	syntheticYAML := fmt.Sprintf(`portable_python_engine:
  version: %s
  origin: downstream
  upstream_version: %s
  base_revision: %s
  revision: %d
  abi_version: %d
  abi_header_sha256: %s
  cpython_wasm_sha256: %s
  metered_wasm_sha256: %s
  import_inventory_count: %d
  import_inventory_sha256: %s
  license: PSF-2.0
  artifacts:
    - goos: linux
      goarch: amd64
      library_name: libpw_cpython_wasi.so
      url: https://example.invalid/v0.6.0-linux-amd64.tar.gz
      sha256: %s
      bytes: %d
      engine_tag: pw-cpython-wasi-engine-v0.6.0
      source_commit: %s
portable_python_engine_selection:
  tag: pw-cpython-wasi-engine-v0.6.1
  producer_commit: %s
  descriptor_sha256: 4516787501d1044dbe6027b82a96b7a82acb1199cac59dbd49281ac156ab7b34
`,
		baseManifest.Engine.Version, baseManifest.Engine.UpstreamVersion, baseCommit, baseManifest.Engine.Revision,
		baseManifest.Engine.ABIVersion, baseManifest.Engine.ABIHeaderSHA256, baseManifest.Engine.CPythonWasmSHA256,
		baseManifest.Engine.MeteredWasmSHA256, baseManifest.Engine.ImportInventoryCount, baseManifest.Engine.ImportInventorySHA256,
		libHex, len(stubLib), linuxCommit, baseCommit)

	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "bundled-manifest.yaml")
	testutil.FailErr(t, "write synthetic manifest", os.WriteFile(manifestPath, []byte(syntheticYAML), 0o644))

	m, err := pythonruntime.LoadBundledEngineManifestFile(manifestPath)
	testutil.FailErr(t, "load synthetic manifest", err)
	encoded, err := m.EncodedBuildIdentity("linux", "amd64")
	testutil.FailErr(t, "encode linux/amd64 build identity", err)

	root := t.TempDir()
	engineDir := pythonruntime.StagedEngineDir(root)
	testutil.FailErr(t, "mkdir engine dir", os.MkdirAll(engineDir, 0o755))
	testutil.FailErr(t, "write stub lib", os.WriteFile(filepath.Join(engineDir, "libpw_cpython_wasi.so"), stubLib, 0o644))

	writeAM := func(tag, commit string) {
		am := fmt.Sprintf(`{"schema_version":%q,"version":%q,"engine_tag":%q,"source_commit":%q,"goos":"linux","goarch":"amd64","platform":"linux-amd64","abi_version":%d,"abi_header_sha256":%q,"library_name":"libpw_cpython_wasi.so","library_sha256":%q,"library_bytes":%d,"cpython_wasm_sha256":%q,"metered_wasm_sha256":%q,"import_inventory_count":%d,"import_inventory_sha256":%q}`,
			pythonruntime.EngineArtifactManifestSchemaVersion, m.Engine.Version, tag, commit, m.Engine.ABIVersion,
			m.Engine.ABIHeaderSHA256, libHex, len(stubLib), m.Engine.CPythonWasmSHA256,
			m.Engine.MeteredWasmSHA256, m.Engine.ImportInventoryCount, m.Engine.ImportInventorySHA256)
		testutil.FailErr(t, "write artifact-manifest.json",
			os.WriteFile(filepath.Join(engineDir, "artifact-manifest.json"), []byte(am), 0o644))
	}

	// Matching per-platform v0.6.0 engine_tag + source_commit passes under stamped build identity.
	writeAM("pw-cpython-wasi-engine-v0.6.0", linuxCommit)
	testutil.FailErr(t, "verify matching v0.6.0 staged engine with build identity",
		run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", root, "-goos", "linux", "-goarch", "amd64", "-build-identity", encoded}))

	// Mismatched v0.6.1 engine_tag in staged artifact-manifest.json fails closed pre-sign.
	writeAM("pw-cpython-wasi-engine-v0.6.1", linuxCommit)
	err = run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", root, "-goos", "linux", "-goarch", "amd64", "-build-identity", encoded})
	if err == nil || !strings.Contains(err.Error(), "engine_tag mismatch") {
		t.Fatalf("expected engine_tag mismatch error, got %v", err)
	}

	// Mismatched source_commit in staged artifact-manifest.json also fails closed pre-sign.
	writeAM("pw-cpython-wasi-engine-v0.6.0", baseCommit)
	err = run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", root, "-goos", "linux", "-goarch", "amd64", "-build-identity", encoded})
	if err == nil || !strings.Contains(err.Error(), "source_commit mismatch") {
		t.Fatalf("expected source_commit mismatch error, got %v", err)
	}

	// Wrong-platform target against a linux/amd64 build identity fails closed pre-sign.
	writeAM("pw-cpython-wasi-engine-v0.6.0", linuxCommit)
	err = run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", root, "-goos", "darwin", "-goarch", "arm64", "-build-identity", encoded})
	if err == nil || !strings.Contains(err.Error(), "platform mismatch") {
		t.Fatalf("expected platform mismatch error, got %v", err)
	}

	// Substituted library bytes/hash fails closed pre-sign.
	testutil.FailErr(t, "write tampered stub lib", os.WriteFile(filepath.Join(engineDir, "libpw_cpython_wasi.so"), []byte("tampered-so-payload"), 0o644))
	err = run([]string{"-mode", "verify", "-manifest", manifestPath, "-root", root, "-goos", "linux", "-goarch", "amd64", "-build-identity", encoded})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error for substituted library, got %v", err)
	}

	// verify-bundle fails closed when manifest cannot be loaded.
	err = run([]string{"-mode", "verify-bundle", "-manifest", filepath.Join(dir, "missing.yaml"), "-root", root, "-goos", "linux", "-goarch", "amd64", "-build-identity", encoded})
	if err == nil {
		t.Fatalf("expected error for missing manifest in verify-bundle")
	}

	// Explicit -image-dir / -engine-dir must both be supplied and both must verify.
	err = run([]string{"-mode", "verify-bundle", "-manifest", manifestPath, "-image-dir", engineDir, "-goos", "linux", "-goarch", "amd64"})
	if err == nil || !strings.Contains(err.Error(), "must both be set together") {
		t.Fatalf("expected paired flag error, got %v", err)
	}
	emptyDir := t.TempDir()
	err = run([]string{"-mode", "verify-bundle", "-manifest", manifestPath, "-image-dir", emptyDir, "-engine-dir", engineDir, "-goos", "linux", "-goarch", "amd64"})
	if err == nil {
		t.Fatalf("expected error for invalid explicit -image-dir / -engine-dir pair")
	}
}

func TestStageBundlePreservesExistingPairOnEngineFetchFailure(t *testing.T) {
	baseManifest, err := pythonruntime.LoadBundledEngineManifest()
	testutil.FailErr(t, "load bundled manifest", err)

	work := t.TempDir()
	srcImg := filepath.Join(work, "src-image")
	for _, sub := range []string{"bin", "lib", "packages/__pycache__"} {
		testutil.FailErr(t, "mkdir src-image subdir", os.MkdirAll(filepath.Join(srcImg, sub), 0o755))
	}
	wasmBytes := []byte("fake-cpython-wasm")
	siteBytes := []byte("# stdlib\n")
	pkgBytes := []byte("X = 1\n")
	validPyc := []byte{
		0xcb, 0x0d, 0x0d, 0x0a,
		0x03, 0x00, 0x00, 0x00,
		0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
		0xe3, 0x00, 0x00, 0x00,
	}
	for rel, content := range map[string][]byte{
		filepath.Join("bin", "python.wasm"):                             wasmBytes,
		filepath.Join("lib", "site.py"):                                 siteBytes,
		filepath.Join("packages", "mod.py"):                             pkgBytes,
		filepath.Join("packages", "__pycache__", "mod.cpython-312.pyc"): validPyc,
	} {
		testutil.FailErr(t, "write src-image file", os.WriteFile(filepath.Join(srcImg, rel), content, 0o644))
	}

	stdlibSHA, err := testutil.HashTree(filepath.Join(srcImg, "lib"))
	testutil.FailErr(t, "hash stdlib tree", err)
	pkgSHA, err := testutil.HashTree(filepath.Join(srcImg, "packages"))
	testutil.FailErr(t, "hash packages tree", err)
	pycHash := sha256.New()
	pycHash.Write([]byte("packages/__pycache__/mod.cpython-312.pyc"))
	pycHash.Write([]byte{0})
	pycHash.Write([]byte(sumHex(validPyc)))
	pycHash.Write([]byte{'\n'})
	pycTreeSHA := hex.EncodeToString(pycHash.Sum(nil))

	im := pythonruntime.ImageManifest{
		SchemaVersion: pythonruntime.ImageManifestSchemaVersion,
		ImageID:       "pp-cpython-3.12.0-wasi-testatomic",
		Interpreter: pythonruntime.InterpreterSpec{
			Name:              "cpython",
			Version:           "3.12.0",
			WasmPath:          "bin/python.wasm",
			WasmSHA256:        sumHex(wasmBytes),
			MeteredWasmSHA256: baseManifest.Engine.MeteredWasmSHA256,
			StdlibPath:        "lib",
			StdlibSHA256:      stdlibSHA,
		},
		PackagesRoot:          "packages",
		PackagesTreeSHA256:    pkgSHA,
		ImportInventorySHA256: pythonruntime.ExpectedNativeEngineImportInventorySHA256,
		Bytecode: &pythonruntime.BytecodeSpec{
			InvalidationMode: "checked-hash",
			CPythonVersion:   "3.12",
			MagicHex:         pythonruntime.CPython312BytecodeMagicHex,
			PycCount:         1,
			PycTreeSHA256:    pycTreeSHA,
		},
	}
	manBytes, err := json.MarshalIndent(im, "", "  ")
	testutil.FailErr(t, "marshal synthetic image manifest", err)
	testutil.FailErr(t, "write synthetic image-manifest.json", os.WriteFile(filepath.Join(srcImg, "image-manifest.json"), manBytes, 0o644))

	stubLib := []byte("fake-engine-payload")
	syntheticYAML := fmt.Sprintf(`portable_python_engine:
  version: %s
  origin: downstream
  upstream_version: %s
  base_revision: 6a55cbd00d0b5137e64046b1fe7b40093819f818
  revision: %d
  abi_version: %d
  abi_header_sha256: %s
  cpython_wasm_sha256: %s
  metered_wasm_sha256: %s
  import_inventory_count: %d
  import_inventory_sha256: %s
  license: PSF-2.0
  artifacts:
    - goos: linux
      goarch: amd64
      library_name: libpw_cpython_wasi.so
      url: http://127.0.0.1:1/unreachable-engine.tar.gz
      sha256: %s
      bytes: %d
portable_python_image:
  image_id: %s
  archive_name: synthetic-image.tar.gz
  archive_sha256: %s
  archive_bytes: 123
  manifest_sha256: %s
  packages_tree_sha256: %s
  bytecode_invalidation_mode: checked-hash
  bytecode_magic_hex: cb0d0d0a
  pyc_count: 1
  pyc_tree_sha256: %s
  cpython_wasm_sha256: %s
  metered_wasm_sha256: %s
  import_inventory_sha256: %s
  url: https://releases.example.invalid/synthetic-image.tar.gz
`,
		baseManifest.Engine.Version, baseManifest.Engine.UpstreamVersion, baseManifest.Engine.Revision,
		baseManifest.Engine.ABIVersion, baseManifest.Engine.ABIHeaderSHA256, sumHex(wasmBytes),
		baseManifest.Engine.MeteredWasmSHA256, baseManifest.Engine.ImportInventoryCount, baseManifest.Engine.ImportInventorySHA256,
		sumHex(stubLib), len(stubLib),
		im.ImageID, sumHex([]byte("archive")), sumHex(manBytes), pkgSHA, pycTreeSHA,
		sumHex(wasmBytes), baseManifest.Engine.MeteredWasmSHA256, baseManifest.Engine.ImportInventorySHA256)

	manifestPath := filepath.Join(work, "broken-engine-manifest.yaml")
	testutil.FailErr(t, "write broken manifest", os.WriteFile(manifestPath, []byte(syntheticYAML), 0o644))

	bundleRoot := filepath.Join(work, "bundle-root")
	priorImageDir := pythonruntime.StagedImageDir(bundleRoot)
	priorEngineDir := pythonruntime.StagedEngineDir(bundleRoot)
	testutil.FailErr(t, "mkdir prior image", os.MkdirAll(priorImageDir, 0o755))
	testutil.FailErr(t, "mkdir prior engine", os.MkdirAll(priorEngineDir, 0o755))
	const priorImageSentinel = "prior-image-sentinel"
	const priorEngineSentinel = "prior-engine-sentinel"
	testutil.FailErr(t, "write prior image sentinel", os.WriteFile(filepath.Join(priorImageDir, "sentinel.txt"), []byte(priorImageSentinel), 0o644))
	testutil.FailErr(t, "write prior engine sentinel", os.WriteFile(filepath.Join(priorEngineDir, "sentinel.txt"), []byte(priorEngineSentinel), 0o644))

	err = run([]string{
		"-mode", "stage-bundle",
		"-manifest", manifestPath,
		"-image-source", srcImg,
		"-cache-dir", filepath.Join(work, "empty-cache"),
		"-root", bundleRoot,
		"-goos", "linux",
		"-goarch", "amd64",
	})
	if err == nil {
		t.Fatalf("expected stage-bundle to fail when engine fetch fails")
	}
	if strings.Contains(err.Error(), "stage image") || !strings.Contains(err.Error(), "unreachable-engine.tar.gz") {
		t.Fatalf("expected failure during engine fetch, got %v", err)
	}

	gotImage, err := os.ReadFile(filepath.Join(priorImageDir, "sentinel.txt"))
	testutil.FailErr(t, "read preserved prior image sentinel", err)
	if string(gotImage) != priorImageSentinel {
		t.Fatalf("prior staged image was overwritten before engine fetch failed: got %q", string(gotImage))
	}
	gotEngine, err := os.ReadFile(filepath.Join(priorEngineDir, "sentinel.txt"))
	testutil.FailErr(t, "read preserved prior engine sentinel", err)
	if string(gotEngine) != priorEngineSentinel {
		t.Fatalf("prior staged engine was disturbed on failed stage-bundle: got %q", string(gotEngine))
	}
}
