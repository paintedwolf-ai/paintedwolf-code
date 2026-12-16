package pythonruntime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonnative"
)

// minimalNoopWasmModule is a valid Wasm 1.0 module with an empty _start export
// and a 1-page memory export, allowing wazero backend selection tests without
// needing a full CPython WASI image.
var minimalNoopWasmModule = []byte{
	0x00, 0x61, 0x73, 0x6d, // \0asm
	0x01, 0x00, 0x00, 0x00, // version 1
	// Type section: 1 type () -> ()
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
	// Function section: 1 func of type 0
	0x03, 0x02, 0x01, 0x00,
	// Memory section: 1 memory, min 1 page
	0x05, 0x03, 0x01, 0x00, 0x01,
	// Export section: "memory" (mem 0), "_start" (func 0)
	0x07, 0x13, 0x02,
	0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
	0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x00,
	// Code section: 1 body (empty, end)
	0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b,
}

func TestLibraryNameForPlatformCrossTarget(t *testing.T) {
	t.Parallel()

	// Cross-target resolution works identically regardless of the running host.
	gotDarwin, err := LibraryNameForPlatform("darwin", "arm64")
	if err != nil || gotDarwin != "libpw_cpython_wasi.dylib" {
		t.Fatalf("LibraryNameForPlatform(darwin, arm64) = (%q, %v), want (libpw_cpython_wasi.dylib, nil)", gotDarwin, err)
	}
	gotLinux, err := LibraryNameForPlatform("linux", "amd64")
	if err != nil || gotLinux != "libpw_cpython_wasi.so" {
		t.Fatalf("LibraryNameForPlatform(linux, amd64) = (%q, %v), want (libpw_cpython_wasi.so, nil)", gotLinux, err)
	}
	gotLinuxArm64, err := LibraryNameForPlatform("linux", "arm64")
	if err != nil || gotLinuxArm64 != "libpw_cpython_wasi.so" {
		t.Fatalf("LibraryNameForPlatform(linux, arm64) = (%q, %v), want (libpw_cpython_wasi.so, nil)", gotLinuxArm64, err)
	}

	// Unknown or unsupported OS/arch pairs are explicitly rejected instead of
	// defaulting to a Linux-style .so filename.
	unsupported := [][2]string{
		{"windows", "amd64"},
		{"freebsd", "amd64"},
		{"darwin", "amd64"},
		{"plan9", "amd64"},
		{"", "amd64"},
		{"linux", ""},
		{"", ""},
	}
	for _, tc := range unsupported {
		name, err := LibraryNameForPlatform(tc[0], tc[1])
		if err == nil {
			t.Errorf("LibraryNameForPlatform(%q, %q) = (%q, nil), want explicit unsupported error", tc[0], tc[1], name)
		}
	}
}

func TestDefaultBackendKindAlwaysNativeAOTAndNoSilentFallback(t *testing.T) {
	t.Parallel()

	if got := DefaultBackendKind(); got != BackendNativeAOT {
		t.Fatalf("DefaultBackendKind() = %q, want %q unconditionally", got, BackendNativeAOT)
	}

	// Default route with no staged engine (or without cgo capability) must fail
	// closed with a NativeEngineVerificationError and never silently fall back
	// to wazero, even when valid WasmBytes are supplied.
	_, err := NewConfiguredRuntime(context.Background(), RuntimeConfig{
		WasmBytes:   minimalNoopWasmModule,
		EngineDir:   t.TempDir(),
		ScratchRoot: t.TempDir(),
	})
	if err == nil {
		t.Fatal("expected NewConfiguredRuntime with default backend to fail closed, got nil error")
	}
	var ve *NativeEngineVerificationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *NativeEngineVerificationError, got %T: %v", err, err)
	}
	if !pythonnative.NativeAOTSupported() {
		if ve.Stage != "capability" {
			t.Fatalf("expected Stage=%q when native AOT capability is unsupported, got %q (%v)", "capability", ve.Stage, err)
		}
		var capErr *pythonnative.UnsupportedCapabilityError
		if !errors.As(err, &capErr) {
			t.Fatalf("expected wrapped *pythonnative.UnsupportedCapabilityError, got %v", err)
		}
	}
}

func TestWazeroExplicitBackendSelectionReportsInstantiatedBackend(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Explicitly request wazero-interpreter on EVERY platform (including Linux)
	// and verify Info().Backend and ExecutionResult.Backend report the actual
	// instantiated backend rather than re-inferring from runtime.GOOS.
	interpRT, err := NewConfiguredRuntime(ctx, RuntimeConfig{
		Backend:     BackendWazeroInterpreter,
		WasmBytes:   minimalNoopWasmModule,
		ScratchRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewConfiguredRuntime(wazero-interpreter): %v", err)
	}
	defer func() { _ = interpRT.Close(ctx) }()

	if got := interpRT.Info().Backend; got != BackendWazeroInterpreter {
		t.Fatalf("interpRT.Info().Backend = %q, want %q", got, BackendWazeroInterpreter)
	}
	res, err := interpRT.Execute(ctx, Invocation{
		ExecutionID: "test-explicit-interp",
		Mode:        ModeCode,
		Code:        "pass",
	})
	if err != nil {
		t.Fatalf("interpRT.Execute: %v", err)
	}
	if res.Backend != BackendWazeroInterpreter {
		t.Fatalf("interpRT ExecutionResult.Backend = %q, want %q", res.Backend, BackendWazeroInterpreter)
	}

	// When the platform adapter allows wazero-compiler as the reference backend
	// (e.g. Linux amd64), verify explicit compiler selection also reports
	// BackendWazeroCompiler accurately.
	if !pythonnative.ReferenceWazeroUsesInterpreter() {
		compRT, err := NewConfiguredRuntime(ctx, RuntimeConfig{
			Backend:     BackendWazeroCompiler,
			WasmBytes:   minimalNoopWasmModule,
			ScratchRoot: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewConfiguredRuntime(wazero-compiler): %v", err)
		}
		defer func() { _ = compRT.Close(ctx) }()

		if got := compRT.Info().Backend; got != BackendWazeroCompiler {
			t.Fatalf("compRT.Info().Backend = %q, want %q", got, BackendWazeroCompiler)
		}
		compRes, err := compRT.Execute(ctx, Invocation{
			ExecutionID: "test-explicit-compiler",
			Mode:        ModeCode,
			Code:        "pass",
		})
		if err != nil {
			t.Fatalf("compRT.Execute: %v", err)
		}
		if compRes.Backend != BackendWazeroCompiler {
			t.Fatalf("compRT ExecutionResult.Backend = %q, want %q", compRes.Backend, BackendWazeroCompiler)
		}
	}
}

func TestCrossTargetSelectionSigningAndUnknownTriples(t *testing.T) {
	t.Parallel()

	// 1. Direct adapter target triple resolution independent of running host.
	darwinSpec, err := pythonnative.ResolveTargetTriple("aarch64-apple-darwin")
	if err != nil {
		t.Fatalf("ResolveTargetTriple(aarch64-apple-darwin): %v", err)
	}
	if darwinSpec.GOOS != "darwin" || darwinSpec.GOARCH != "arm64" || darwinSpec.LibraryName != "libpw_cpython_wasi.dylib" || !darwinSpec.RequiresHardenedSigning {
		t.Fatalf("unexpected darwin target spec: %+v", darwinSpec)
	}

	linuxSpec, err := pythonnative.ResolveTargetTriple("x86_64-unknown-linux-gnu")
	if err != nil {
		t.Fatalf("ResolveTargetTriple(x86_64-unknown-linux-gnu): %v", err)
	}
	if linuxSpec.GOOS != "linux" || linuxSpec.GOARCH != "amd64" || linuxSpec.LibraryName != "libpw_cpython_wasi.so" || linuxSpec.RequiresHardenedSigning {
		t.Fatalf("unexpected linux target spec: %+v", linuxSpec)
	}

	linuxArm64Spec, err := pythonnative.ResolveTargetTriple("aarch64-unknown-linux-gnu")
	if err != nil {
		t.Fatalf("ResolveTargetTriple(aarch64-unknown-linux-gnu): %v", err)
	}
	if linuxArm64Spec.GOOS != "linux" || linuxArm64Spec.GOARCH != "arm64" || linuxArm64Spec.LibraryName != "libpw_cpython_wasi.so" || linuxArm64Spec.RequiresHardenedSigning {
		t.Fatalf("unexpected linux arm64 target spec: %+v", linuxArm64Spec)
	}

	for _, badTriple := range []string{"x86_64-pc-windows-msvc", "freebsd/amd64", ""} {
		if got, err := pythonnative.ResolveTargetTriple(badTriple); err == nil {
			t.Errorf("ResolveTargetTriple(%q) = %+v, nil; want explicit error", badTriple, got)
		}
	}

	// 2. End-to-end SelectEngineRelease consumes adapter signing & library facts.
	commitSHA := strings.Repeat("a", 40)
	validSHA := strings.Repeat("b", 64)
	makeDesc := func(artifacts map[string]EngineReleaseDescriptorArtifact) string {
		var desc EngineReleaseDescriptor
		desc.SchemaVersion = EngineReleaseDescriptorSchemaVersion
		desc.EngineTag = "pw-cpython-wasi-engine-v0.1.0"
		desc.SourceCommit = commitSHA
		desc.ABIVersion = ExpectedNativeEngineABIVersion
		desc.ABIHeaderSHA256 = ExpectedNativeEngineABIHeaderSHA256
		desc.CPython.Version = "3.12.0"
		desc.License = "PSF-2.0 AND Apache-2.0"
		desc.CPython.WasmSHA256 = validSHA
		desc.Metering.MeteredWasmSHA256 = validSHA
		desc.ImportInventory.Count = ExpectedNativeEngineImportCount
		desc.ImportInventory.SHA256 = ExpectedNativeEngineImportInventorySHA256
		desc.Artifacts = artifacts
		raw, err := json.Marshal(desc)
		if err != nil {
			t.Fatalf("marshal descriptor: %v", err)
		}
		p := filepath.Join(t.TempDir(), "release-manifest.json")
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatalf("write descriptor: %v", err)
		}
		return p
	}

	// 2a. Valid cross-target descriptor: darwin hardened=true, linux hardened=false,
	// library_name omitted so adapter fills canonical filenames for both targets.
	okDesc := makeDesc(map[string]EngineReleaseDescriptorArtifact{
		"aarch64-apple-darwin": {
			Platform:         "aarch64-apple-darwin",
			ArchiveName:      "engine-darwin-arm64.tar.gz",
			LibrarySHA256:    validSHA,
			CodesignHardened: true,
		},
		"x86_64-unknown-linux-gnu": {
			Platform:         "x86_64-unknown-linux-gnu",
			ArchiveName:      "engine-linux-amd64.tar.gz",
			LibrarySHA256:    validSHA,
			CodesignHardened: false,
		},
	})
	manifest, err := SelectEngineRelease(context.Background(), SelectEngineReleaseRequest{
		DescriptorSource: okDesc,
		Tag:              "pw-cpython-wasi-engine-v0.1.0",
		ExpectedCommit:   commitSHA,
	})
	if err != nil {
		t.Fatalf("SelectEngineRelease(valid cross-target): %v", err)
	}
	dArt, err := manifest.ArtifactForPlatform("darwin", "arm64")
	if err != nil || dArt.LibraryName != "libpw_cpython_wasi.dylib" {
		t.Fatalf("darwin/arm64 artifact = (%+v, %v), want libpw_cpython_wasi.dylib", dArt, err)
	}
	lArt, err := manifest.ArtifactForPlatform("linux", "amd64")
	if err != nil || lArt.LibraryName != "libpw_cpython_wasi.so" {
		t.Fatalf("linux/amd64 artifact = (%+v, %v), want libpw_cpython_wasi.so", lArt, err)
	}

	// 2b. Unsigned darwin/arm64 artifact must be rejected on every host.
	unsignedDarwinDesc := makeDesc(map[string]EngineReleaseDescriptorArtifact{
		"aarch64-apple-darwin": {
			Platform:         "aarch64-apple-darwin",
			ArchiveName:      "engine-darwin-arm64.tar.gz",
			LibrarySHA256:    validSHA,
			CodesignHardened: false,
		},
	})
	if _, err := SelectEngineRelease(context.Background(), SelectEngineReleaseRequest{
		DescriptorSource: unsignedDarwinDesc,
		Tag:              "pw-cpython-wasi-engine-v0.1.0",
		ExpectedCommit:   commitSHA,
	}); err == nil || !strings.Contains(err.Error(), "hardened-runtime signing") {
		t.Fatalf("expected hardened-runtime signing rejection for unsigned darwin/arm64, got %v", err)
	}

	// 2c. Unknown target triple must be rejected explicitly.
	unknownTripleDesc := makeDesc(map[string]EngineReleaseDescriptorArtifact{
		"x86_64-pc-windows-msvc": {
			Platform:      "x86_64-pc-windows-msvc",
			ArchiveName:   "engine-windows-amd64.tar.gz",
			LibrarySHA256: validSHA,
		},
	})
	if _, err := SelectEngineRelease(context.Background(), SelectEngineReleaseRequest{
		DescriptorSource: unknownTripleDesc,
		Tag:              "pw-cpython-wasi-engine-v0.1.0",
		ExpectedCommit:   commitSHA,
	}); err == nil || !strings.Contains(err.Error(), "unsupported portable python native engine target") {
		t.Fatalf("expected unsupported target error for x86_64-pc-windows-msvc, got %v", err)
	}
}

func testPerArtifactProvenanceManifest(baseCommit, arm64Commit, validSHA string) *BundledEngineManifest {
	return &BundledEngineManifest{
		Engine: EngineReleaseSpec{
			Version:               "3.12.0+paintedwolf.5",
			Origin:                "downstream",
			UpstreamVersion:       "3.12.0",
			BaseRevision:          baseCommit,
			Revision:              5,
			ABIVersion:            ExpectedNativeEngineABIVersion,
			ABIHeaderSHA256:       ExpectedNativeEngineABIHeaderSHA256,
			CPythonWasmSHA256:     validSHA,
			MeteredWasmSHA256:     validSHA,
			ImportInventoryCount:  ExpectedNativeEngineImportCount,
			ImportInventorySHA256: ExpectedNativeEngineImportInventorySHA256,
			License:               "PSF-2.0",
			Artifacts: []EngineReleaseArtifact{
				{
					GOOS:        "linux",
					GOARCH:      "amd64",
					LibraryName: "libpw_cpython_wasi.so",
					URL:         "https://example.invalid/linux-amd64.tar.gz",
					SHA256:      validSHA,
					Bytes:       128,
				},
				{
					GOOS:         "linux",
					GOARCH:       "arm64",
					LibraryName:  "libpw_cpython_wasi.so",
					URL:          "https://example.invalid/linux-arm64.tar.gz",
					SHA256:       validSHA,
					Bytes:        128,
					EngineTag:    "pw-cpython-wasi-engine-v0.5.0",
					SourceCommit: arm64Commit,
				},
			},
		},
		Selection: &EngineSelectionReference{
			Tag:              "pw-cpython-wasi-engine-v0.5.0",
			ProducerCommit:   baseCommit,
			DescriptorSHA256: validSHA,
		},
	}
}

func TestPerArtifactProvenanceVerification(t *testing.T) {
	t.Parallel()

	baseCommit := strings.Repeat("a", 40)
	arm64Commit := strings.Repeat("b", 40)
	validSHA := strings.Repeat("c", 64)

	manifest := testPerArtifactProvenanceManifest(baseCommit, arm64Commit, validSHA)
	if err := ValidateBundledEngineManifest(manifest); err != nil {
		t.Fatalf("ValidateBundledEngineManifest(valid per-artifact provenance): %v", err)
	}

	amd64Art, err := manifest.ArtifactForPlatform("linux", "amd64")
	if err != nil {
		t.Fatalf("ArtifactForPlatform(linux/amd64): %v", err)
	}
	arm64Art, err := manifest.ArtifactForPlatform("linux", "arm64")
	if err != nil {
		t.Fatalf("ArtifactForPlatform(linux/arm64): %v", err)
	}

	// Verify fallback to Selection.ProducerCommit for linux/amd64 and override for linux/arm64.
	amd64AM := buildEngineArtifactManifest(manifest, amd64Art, 128)
	if amd64AM.SourceCommit != baseCommit {
		t.Fatalf("linux/amd64 SourceCommit = %q want %q", amd64AM.SourceCommit, baseCommit)
	}
	arm64AM := buildEngineArtifactManifest(manifest, arm64Art, 128)
	if arm64AM.SourceCommit != arm64Commit {
		t.Fatalf("linux/arm64 SourceCommit = %q want %q", arm64AM.SourceCommit, arm64Commit)
	}

	// Verify file-level provenance checks pass for matching commits and reject mismatched ones.
	dir := t.TempDir()
	arm64Path := filepath.Join(dir, "arm64-manifest.json")
	raw, err := json.Marshal(arm64AM)
	if err != nil {
		t.Fatalf("marshal arm64 artifact manifest: %v", err)
	}
	if err := os.WriteFile(arm64Path, raw, 0o644); err != nil {
		t.Fatalf("write arm64 artifact manifest: %v", err)
	}
	if _, err := VerifyEngineArtifactManifestFile(arm64Path, manifest, arm64Art); err != nil {
		t.Fatalf("VerifyEngineArtifactManifestFile(matching arm64): %v", err)
	}

	// Tampering or omitting per-artifact provenance must fail arm64 verification.
	arm64RejectCases := []struct {
		name    string
		mutate  func(*EngineArtifactManifest)
		wantErr string
	}{
		{name: "wrong source_commit", mutate: func(am *EngineArtifactManifest) { am.SourceCommit = baseCommit }, wantErr: "source_commit mismatch"},
		{name: "missing source_commit", mutate: func(am *EngineArtifactManifest) { am.SourceCommit = "" }, wantErr: "missing required source_commit"},
		{name: "wrong engine_tag", mutate: func(am *EngineArtifactManifest) { am.EngineTag = "pw-cpython-wasi-engine-v0.4.0" }, wantErr: "engine_tag mismatch"},
		{name: "missing engine_tag", mutate: func(am *EngineArtifactManifest) { am.EngineTag = "" }, wantErr: "missing required engine_tag"},
	}
	for _, tc := range arm64RejectCases {
		bad := arm64AM
		tc.mutate(&bad)
		badRaw, err := json.Marshal(bad)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.name, err)
		}
		badPath := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
		if err := os.WriteFile(badPath, badRaw, 0o644); err != nil {
			t.Fatalf("write %s: %v", tc.name, err)
		}
		if _, err := VerifyEngineArtifactManifestFile(badPath, manifest, arm64Art); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.wantErr, err)
		}
	}

	// Legacy compatibility: artifacts without per-artifact pins still allow omitted
	// provenance fields in legacy artifact manifests.
	legacyAM := amd64AM
	legacyAM.EngineTag = ""
	legacyAM.SourceCommit = ""
	legacyRaw, _ := json.Marshal(legacyAM)
	legacyPath := filepath.Join(dir, "legacy-amd64-manifest.json")
	if err := os.WriteFile(legacyPath, legacyRaw, 0o644); err != nil {
		t.Fatalf("write legacy artifact manifest: %v", err)
	}
	if _, err := VerifyEngineArtifactManifestFile(legacyPath, manifest, amd64Art); err != nil {
		t.Fatalf("VerifyEngineArtifactManifestFile(legacy omitted provenance): %v", err)
	}

	// Invalid per-artifact source_commit must be rejected by manifest validation.
	badManifest := *manifest
	badManifest.Engine.Artifacts = append([]EngineReleaseArtifact(nil), manifest.Engine.Artifacts...)
	badManifest.Engine.Artifacts[1].SourceCommit = "not-a-sha"
	if err := ValidateBundledEngineManifest(&badManifest); err == nil || !strings.Contains(err.Error(), "40-char lowercase git SHA") {
		t.Fatalf("expected invalid source_commit validation error, got %v", err)
	}
}

func TestBuildIdentityPreservesPerPlatformEngineProvenance(t *testing.T) {
	manifest, err := LoadBundledEngineManifest()
	if err != nil {
		t.Fatalf("LoadBundledEngineManifest: %v", err)
	}
	dir := t.TempDir()

	platforms := []struct {
		goos   string
		goarch string
	}{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "arm64"},
	}
	for _, plat := range platforms {
		t.Run(plat.goos+"-"+plat.goarch, func(t *testing.T) {
			plainArt, err := manifest.ArtifactForPlatform(plat.goos, plat.goarch)
			if err != nil {
				t.Fatalf("ArtifactForPlatform(%s/%s): %v", plat.goos, plat.goarch, err)
			}
			wantTag, wantCommit := expectedArtifactProvenance(manifest, plainArt)

			encoded, err := manifest.EncodedBuildIdentity(plat.goos, plat.goarch)
			if err != nil {
				t.Fatalf("EncodedBuildIdentity(%s/%s): %v", plat.goos, plat.goarch, err)
			}
			bound, err := ManifestWithEngineBuildIdentity(manifest, encoded)
			if err != nil {
				t.Fatalf("ManifestWithEngineBuildIdentity(%s/%s): %v", plat.goos, plat.goarch, err)
			}
			boundArt, err := bound.ArtifactForPlatform(plat.goos, plat.goarch)
			if err != nil {
				t.Fatalf("bound.ArtifactForPlatform(%s/%s): %v", plat.goos, plat.goarch, err)
			}
			gotTag, gotCommit := expectedArtifactProvenance(bound, boundArt)
			if gotTag != wantTag {
				t.Fatalf("bound engine_tag mismatch: got %q want %q", gotTag, wantTag)
			}
			if gotCommit != wantCommit {
				t.Fatalf("bound source_commit mismatch: got %q want %q", gotCommit, wantCommit)
			}

			// Verify staged artifact-manifest.json matching plain manifest passes under bound build identity.
			am := buildEngineArtifactManifest(manifest, plainArt, plainArt.Bytes)
			amPath := filepath.Join(dir, plat.goos+"-"+plat.goarch+"-ok.json")
			raw, err := json.Marshal(am)
			if err != nil {
				t.Fatalf("marshal artifact manifest: %v", err)
			}
			if err := os.WriteFile(amPath, raw, 0o644); err != nil {
				t.Fatalf("write artifact manifest: %v", err)
			}
			if _, err := VerifyEngineArtifactManifestFile(amPath, bound, boundArt); err != nil {
				t.Fatalf("VerifyEngineArtifactManifestFile(bound matching): %v", err)
			}

			// Mismatched engine_tag in staged artifact-manifest.json must fail closed under bound build identity.
			badAM := am
			badAM.EngineTag = "pw-cpython-wasi-engine-v9.9.9"
			badRaw, err := json.Marshal(badAM)
			if err != nil {
				t.Fatalf("marshal bad artifact manifest: %v", err)
			}
			badPath := filepath.Join(dir, plat.goos+"-"+plat.goarch+"-bad.json")
			if err := os.WriteFile(badPath, badRaw, 0o644); err != nil {
				t.Fatalf("write bad artifact manifest: %v", err)
			}
			if _, err := VerifyEngineArtifactManifestFile(badPath, bound, boundArt); err == nil || !strings.Contains(err.Error(), "engine_tag mismatch") {
				t.Fatalf("expected engine_tag mismatch for tampered staged manifest, got %v", err)
			}

			// Mismatched source_commit in staged artifact-manifest.json must also fail closed under bound build identity.
			badCommitAM := am
			badCommitAM.SourceCommit = strings.Repeat("f", 40)
			badCommitRaw, err := json.Marshal(badCommitAM)
			if err != nil {
				t.Fatalf("marshal bad commit artifact manifest: %v", err)
			}
			badCommitPath := filepath.Join(dir, plat.goos+"-"+plat.goarch+"-bad-commit.json")
			if err := os.WriteFile(badCommitPath, badCommitRaw, 0o644); err != nil {
				t.Fatalf("write bad commit artifact manifest: %v", err)
			}
			if _, err := VerifyEngineArtifactManifestFile(badCommitPath, bound, boundArt); err == nil || !strings.Contains(err.Error(), "source_commit mismatch") {
				t.Fatalf("expected source_commit mismatch for tampered staged manifest, got %v", err)
			}

			// Mismatched library_sha256 in staged artifact-manifest.json must fail closed under bound build identity.
			badHashAM := am
			badHashAM.LibrarySHA256 = strings.Repeat("a", 64)
			badHashRaw, err := json.Marshal(badHashAM)
			if err != nil {
				t.Fatalf("marshal bad hash artifact manifest: %v", err)
			}
			badHashPath := filepath.Join(dir, plat.goos+"-"+plat.goarch+"-bad-hash.json")
			if err := os.WriteFile(badHashPath, badHashRaw, 0o644); err != nil {
				t.Fatalf("write bad hash artifact manifest: %v", err)
			}
			if _, err := VerifyEngineArtifactManifestFile(badHashPath, bound, boundArt); err == nil || !strings.Contains(err.Error(), "library_sha256 mismatch") {
				t.Fatalf("expected library_sha256 mismatch for tampered staged manifest, got %v", err)
			}

			// Cross-platform lookup on a bound manifest must fail closed rather than falling back.
			otherGOOS, otherGOARCH := "darwin", "arm64"
			if plat.goos == "darwin" {
				otherGOOS, otherGOARCH = "linux", "amd64"
			}
			if _, err := bound.ArtifactForPlatform(otherGOOS, otherGOARCH); err == nil || !strings.Contains(err.Error(), "platform mismatch") {
				t.Fatalf("expected platform mismatch for bound %s/%s requesting %s/%s, got %v", plat.goos, plat.goarch, otherGOOS, otherGOARCH, err)
			}

			// Substituted build-identity fields must be rejected at bind time.
			rawID, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("decode build identity: %v", err)
			}
			var decodedID EngineBuildIdentity
			if err := json.Unmarshal(rawID, &decodedID); err != nil {
				t.Fatalf("unmarshal build identity: %v", err)
			}
			encodeID := func(id EngineBuildIdentity) string {
				b, err := json.Marshal(id)
				if err != nil {
					t.Fatalf("marshal build identity: %v", err)
				}
				return base64.StdEncoding.EncodeToString(b)
			}
			mutations := []struct {
				name    string
				mutate  func(*EngineBuildIdentity)
				wantErr string
			}{
				{"substituted_tag", func(id *EngineBuildIdentity) { id.EngineTag = "pw-cpython-wasi-engine-v9.9.9" }, "engine_tag mismatch"},
				{"omitted_tag", func(id *EngineBuildIdentity) { id.EngineTag = "" }, "engine_tag mismatch"},
				{"substituted_source", func(id *EngineBuildIdentity) { id.SourceCommit = strings.Repeat("e", 40) }, "source_commit mismatch"},
				{"omitted_source", func(id *EngineBuildIdentity) { id.SourceCommit = "" }, "source_commit mismatch"},
				{"substituted_version", func(id *EngineBuildIdentity) { id.Version = "3.12.0+paintedwolf.99" }, "version mismatch"},
				{"substituted_library_name", func(id *EngineBuildIdentity) { id.LibraryName = "libwrong.so" }, "library_name mismatch"},
				{"substituted_hash", func(id *EngineBuildIdentity) { id.LibrarySHA256 = strings.Repeat("b", 64) }, "library_sha256 mismatch"},
				{"substituted_bytes", func(id *EngineBuildIdentity) { id.LibraryBytes++ }, "library_bytes mismatch"},
				{"unpinned_platform", func(id *EngineBuildIdentity) { id.GOOS, id.GOARCH = "windows", "amd64" }, "is not pinned"},
			}
			for _, tc := range mutations {
				mutated := decodedID
				tc.mutate(&mutated)
				if _, err := ManifestWithEngineBuildIdentity(manifest, encodeID(mutated)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("mutation %s: expected error containing %q, got %v", tc.name, tc.wantErr, err)
				}
			}
		})
	}
}
