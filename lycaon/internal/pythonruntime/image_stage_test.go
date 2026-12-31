package pythonruntime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func buildImageArchiveTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		testutil.FailErr(t, "tw.Close failed", err)
	}
	if err := gz.Close(); err != nil {
		testutil.FailErr(t, "gz.Close failed", err)
	}
	return buf.Bytes()
}

func TestEmbeddedBundledManifestPinsImageAndEngine(t *testing.T) {
	m, err := LoadBundledEngineManifest()
	if err != nil {
		t.Fatalf("LoadBundledEngineManifest failed: %v", err)
	}
	if err := ValidateBundledEngineManifest(m); err != nil {
		t.Fatalf("ValidateBundledEngineManifest failed: %v", err)
	}
	if m.Image == nil {
		t.Fatal("embedded bundled-manifest.yaml must pin portable_python_image")
	}
	if m.Image.BytecodeInvalidationMode != "checked-hash" || m.Image.PycCount <= 0 {
		t.Fatalf("unexpected bundled image bytecode spec: %+v", m.Image)
	}
	if m.Selection == nil || m.Selection.Tag != "pw-cpython-wasi-engine-v0.6.1" {
		t.Fatalf("expected v0.6.1 engine selection, got %+v", m.Selection)
	}
	const releasePrefix = "https://github.com/paintedwolf-ai/paintedwolf-python-engine/releases/download/"
	for _, art := range m.Engine.Artifacts {
		releaseTag := m.Selection.Tag
		if art.EngineTag != "" {
			releaseTag = art.EngineTag
		}
		if art.GOOS == "linux" && art.GOARCH == "arm64" {
			releaseTag += "-linux-arm64"
		}
		wantURL := releasePrefix + releaseTag + "/" + art.ArchiveName
		if art.URL != wantURL {
			t.Errorf("engine artifact %s/%s url=%q want %q", art.GOOS, art.GOARCH, art.URL, wantURL)
		}
	}
	idSuffix := strings.TrimPrefix(m.Image.ImageID, "pp-cpython-3.12.0-wasi-")
	wantImgURL := releasePrefix + "pw-cpython-wasi-image-" + idSuffix + "/" + m.Image.ArchiveName
	if m.Image.URL != wantImgURL {
		t.Errorf("image url=%q want %q", m.Image.URL, wantImgURL)
	}
}

func buildTestCheckedHashImageFixture(t *testing.T, work string) (*BundledEngineManifest, string, []byte) {
	t.Helper()
	srcImg := filepath.Join(work, "src-image")
	for _, sub := range []string{"bin", "lib", "packages/__pycache__"} {
		if err := os.MkdirAll(filepath.Join(srcImg, sub), 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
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
		if err := os.WriteFile(filepath.Join(srcImg, rel), content, 0o644); err != nil {
			testutil.FailErr(t, "write file", err)
		}
	}

	wasmSHA := sha256Hex(wasmBytes)
	meteredSHA := "774a08a7863c1dee1b2f21bb80fb9964f0dd5dc27bdf2294bdd8a11934e893c6"
	stdlibSHA, _ := testutil.HashTree(filepath.Join(srcImg, "lib"))
	pkgSHA, _ := testutil.HashTree(filepath.Join(srcImg, "packages"))
	pycTreeSHA, _ := hashRelativeFiles(srcImg, []string{"packages/__pycache__/mod.cpython-312.pyc"})

	im := ImageManifest{
		SchemaVersion: ImageManifestSchemaVersion,
		ImageID:       "pp-cpython-3.12.0-wasi-testpyc",
		Interpreter: InterpreterSpec{
			Name:              "cpython",
			Version:           "3.12.0",
			WasmPath:          "bin/python.wasm",
			WasmSHA256:        wasmSHA,
			MeteredWasmSHA256: meteredSHA,
			StdlibPath:        "lib",
			StdlibSHA256:      stdlibSHA,
		},
		PackagesRoot:          "packages",
		PackagesTreeSHA256:    pkgSHA,
		ImportInventorySHA256: ExpectedNativeEngineImportInventorySHA256,
		Bytecode: &BytecodeSpec{
			InvalidationMode: "checked-hash",
			CPythonVersion:   "3.12",
			MagicHex:         CPython312BytecodeMagicHex,
			PycCount:         1,
			PycTreeSHA256:    pycTreeSHA,
		},
	}
	manBytes, err := json.MarshalIndent(im, "", "  ")
	testutil.FailErr(t, "json.MarshalIndent failed", err)
	manSHA := sha256Hex(manBytes)

	archiveBytes := buildImageArchiveTarGz(t, map[string][]byte{
		"image/bin/python.wasm":                          wasmBytes,
		"image/lib/site.py":                              siteBytes,
		"image/packages/mod.py":                          pkgBytes,
		"image/packages/__pycache__/mod.cpython-312.pyc": validPyc,
		"image/image-manifest.json":                      manBytes,
	})
	devDir := filepath.Join(work, "dev-artifacts")
	if err := os.MkdirAll(filepath.Join(devDir, "PY08", "image"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	archiveName := "portable-python-image-pyc.tar.gz"
	if err := os.WriteFile(filepath.Join(devDir, "PY08", "image", archiveName), archiveBytes, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	m := &BundledEngineManifest{
		Engine: EngineReleaseSpec{
			Version:               "3.12.0+paintedwolf.1",
			Origin:                "downstream",
			UpstreamVersion:       "3.12.0",
			BaseRevision:          "c8dc215cbd465623592b996f56c394124053d3b2",
			Revision:              1,
			ABIVersion:            ExpectedNativeEngineABIVersion,
			ABIHeaderSHA256:       ExpectedNativeEngineABIHeaderSHA256,
			CPythonWasmSHA256:     wasmSHA,
			MeteredWasmSHA256:     meteredSHA,
			ImportInventoryCount:  ExpectedNativeEngineImportCount,
			ImportInventorySHA256: ExpectedNativeEngineImportInventorySHA256,
			License:               "PSF-2.0 AND Apache-2.0",
			Artifacts: []EngineReleaseArtifact{
				{
					GOOS:        "linux",
					GOARCH:      "amd64",
					LibraryName: "libpw_cpython_wasi.so",
					URL:         "https://example.invalid/lib.tar.gz",
					SHA256:      "94fb1994107f9fa0396e740cdc5cc3cdaaf73f3807df41de000df4eba9cd80b4",
				},
			},
		},
		Image: &BundledImageSpec{
			ImageID:                  im.ImageID,
			ArchiveName:              archiveName,
			ArchiveSHA256:            sha256Hex(archiveBytes),
			ArchiveBytes:             int64(len(archiveBytes)),
			ManifestSHA256:           manSHA,
			PackagesTreeSHA256:       pkgSHA,
			CPythonWasmSHA256:        wasmSHA,
			MeteredWasmSHA256:        meteredSHA,
			ImportInventorySHA256:    ExpectedNativeEngineImportInventorySHA256,
			BytecodeInvalidationMode: "checked-hash",
			BytecodeMagicHex:         CPython312BytecodeMagicHex,
			PycCount:                 1,
			PycTreeSHA256:            pycTreeSHA,
			URL:                      "https://example.invalid/portable-python-image-pyc.tar.gz",
		},
	}
	return m, devDir, pkgBytes
}

func TestStageImageArtifactPurgesStaleAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	work := t.TempDir()
	m, devDir, pkgBytes := buildTestCheckedHashImageFixture(t, work)

	// Pre-populate a stale file in <stageRoot>/portable-python/image to prove clean replacement.
	stageRoot := filepath.Join(work, "stage-root")
	staleFile := filepath.Join(StagedImageDir(stageRoot), "stale-from-old-version.txt")
	if err := os.MkdirAll(filepath.Dir(staleFile), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(staleFile, []byte("stale"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	stagedDir, err := StageImageArtifact(ctx, m, "", stageRoot, devDir, nil)
	if err != nil {
		t.Fatalf("StageImageArtifact failed: %v", err)
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale file to be purged on replacement, stat err=%v", err)
	}
	if _, err := VerifyStagedImageArtifact(m, stageRoot); err != nil {
		t.Fatalf("VerifyStagedImageArtifact failed: %v", err)
	}

	// Tampering staged package data must fail VerifyStagedImageArtifact.
	if err := os.WriteFile(filepath.Join(stagedDir, "packages", "mod.py"), []byte("X = 2 # corrupted\n"), 0o644); err != nil {
		testutil.FailErr(t, "corrupt package data", err)
	}
	if _, err := VerifyStagedImageArtifact(m, stageRoot); err == nil {
		t.Fatal("expected VerifyStagedImageArtifact to fail on corrupted package data in packages/")
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "packages", "mod.py"), pkgBytes, 0o644); err != nil {
		testutil.FailErr(t, "restore package data", err)
	}

	// Wrong engine identity (mismatched metered_wasm_sha256) must fail closed.
	mWrongEngine := *m
	mWrongEngine.Engine.MeteredWasmSHA256 = strings.Repeat("f", 64)
	if _, err := VerifyStagedImageArtifact(&mWrongEngine, stageRoot); err == nil {
		t.Fatal("expected VerifyStagedImageArtifact to fail closed for wrong engine identity")
	}

	// Extra stale file in packages/ must fail VerifyStagedImageArtifact.
	if err := os.WriteFile(filepath.Join(stagedDir, "packages", "extra-stale.py"), []byte("bad"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if _, err := VerifyStagedImageArtifact(m, stageRoot); err == nil {
		t.Fatal("expected VerifyStagedImageArtifact to fail on extra stale file in packages/")
	}

	// Missing image source with no dev artifact and invalid URL must fail closed.
	mMissing := *m
	imgCopy := *m.Image
	imgCopy.ArchiveName = "nonexistent-image-archive.tar.gz"
	imgCopy.URL = ""
	mMissing.Image = &imgCopy
	if _, err := StageImageArtifact(ctx, &mMissing, "", filepath.Join(work, "missing-stage"), filepath.Join(work, "empty"), nil); err == nil {
		t.Fatal("expected StageImageArtifact to fail closed when image archive is missing")
	}
}

func TestReplaceBundlePairAtomicRollsBackOnMissingEngine(t *testing.T) {
	stageRoot := t.TempDir()
	parent := filepath.Join(stageRoot, "portable-python")
	oldImg := StagedImageDir(stageRoot)
	oldEng := StagedEngineDir(stageRoot)
	testutil.FailErr(t, "mkdir old image", os.MkdirAll(oldImg, 0o755))
	testutil.FailErr(t, "mkdir old engine", os.MkdirAll(oldEng, 0o755))
	testutil.FailErr(t, "write old image marker", os.WriteFile(filepath.Join(oldImg, "marker.txt"), []byte("old-image"), 0o644))
	testutil.FailErr(t, "write old engine marker", os.WriteFile(filepath.Join(oldEng, "marker.txt"), []byte("old-engine"), 0o644))

	stagingDir := filepath.Join(parent, ".bundle-staging-1")
	testutil.FailErr(t, "mkdir staging", os.Mkdir(stagingDir, 0o700))
	newImg := filepath.Join(stagingDir, "image")
	testutil.FailErr(t, "mkdir new image", os.MkdirAll(newImg, 0o755))
	testutil.FailErr(t, "write new image marker", os.WriteFile(filepath.Join(newImg, "marker.txt"), []byte("new-image"), 0o644))

	stagingRel := filepath.Base(stagingDir)
	err := ReplaceBundlePairAtomic(
		stageRoot,
		filepath.Join(stagingRel, "image"),
		filepath.Join(stagingRel, "missing-engine"),
	)
	if err == nil {
		t.Fatalf("expected ReplaceBundlePairAtomic to fail when staged engine is missing")
	}

	gotImg, err := os.ReadFile(filepath.Join(oldImg, "marker.txt"))
	testutil.FailErr(t, "read restored old image marker", err)
	if string(gotImg) != "old-image" {
		t.Fatalf("old image was not rolled back: got %q, want %q", string(gotImg), "old-image")
	}
	gotEng, err := os.ReadFile(filepath.Join(oldEng, "marker.txt"))
	testutil.FailErr(t, "read restored old engine marker", err)
	if string(gotEng) != "old-engine" {
		t.Fatalf("old engine was not restored: got %q, want %q", string(gotEng), "old-engine")
	}
}
