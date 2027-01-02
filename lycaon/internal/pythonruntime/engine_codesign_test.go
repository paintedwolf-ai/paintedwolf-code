package pythonruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeFakeMachOBytes(t *testing.T, path string, extra byte) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	// Little-endian 64-bit Mach-O magic (MH_MAGIC_64 = 0xcffaedfe).
	data := append([]byte{0xcf, 0xfa, 0xed, 0xfe, extra}, make([]byte, 59)...)
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatalf("write fake Mach-O: %v", err)
	}
	return data
}

func writeSignedBindingFile(t *testing.T, dir string, b signedEngineBinding) string {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal binding: %v", err)
	}
	p := filepath.Join(dir, signedEngineBindingFileName)
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	return p
}

func formatDevIDOutput(target, team, ts string) []byte {
	lines := []string{
		"Executable=" + target,
		"Authority=Developer ID Application: Painted Wolf",
	}
	if team != "" {
		lines = append(lines, "TeamIdentifier="+team)
	}
	if ts != "" {
		lines = append(lines, "Timestamp="+ts)
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

type signedDarwinEngineFixture struct {
	root                 string
	appBundle            string
	engineDir            string
	libPath              string
	hostPath             string
	signedSHA            string
	art                  *EngineReleaseArtifact
	validBinding         signedEngineBinding
	verifiedDevIDTargets *[]string
	okRunner             func(ctx context.Context, args ...string) ([]byte, error)
}

func setupSignedDarwinEngineFixture(t *testing.T) *signedDarwinEngineFixture {
	t.Helper()
	root := t.TempDir()
	appBundle := filepath.Join(root, "Painted Wolf Code.app")
	engineDir := filepath.Join(appBundle, "Contents", "Resources", "engine-root", "portable-python", "engine")
	libPath := filepath.Join(engineDir, "libpw_cpython_wasi.dylib")
	hostPath := filepath.Join(appBundle, "Contents", "MacOS", "pw")

	signedBytes := writeFakeMachOBytes(t, libPath, 0x01)
	signedSHA := sha256Hex(signedBytes)
	writeFakeMachOBytes(t, hostPath, 0x02)

	producerSHA := strings.Repeat("a", 64)
	art := &EngineReleaseArtifact{
		GOOS:        "darwin",
		GOARCH:      "arm64",
		LibraryName: "libpw_cpython_wasi.dylib",
		SHA256:      producerSHA,
		Bytes:       128,
	}
	validBinding := signedEngineBinding{
		SchemaVersion:     1,
		LibraryName:       "libpw_cpython_wasi.dylib",
		ProducerSHA256:    producerSHA,
		ProducerSizeBytes: 128,
		SignedSHA256:      signedSHA,
		SignedSizeBytes:   int64(len(signedBytes)),
	}
	writeSignedBindingFile(t, engineDir, validBinding)

	origRunner := codesignCommandRunner
	origSelf := hostExecutablePath
	t.Cleanup(func() {
		codesignCommandRunner = origRunner
		hostExecutablePath = origSelf
	})
	hostExecutablePath = func() (string, error) { return hostPath, nil }

	var verified []string
	okRunner := func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-R" && args[i+1] == "="+developerIDApplicationRequirement {
					verified = append(verified, args[len(args)-1])
				}
			}
			return nil, nil
		}
		return formatDevIDOutput(args[len(args)-1], "TEAM123456", "Dec 6, 2026 at 4:20:00 AM"), nil
	}
	codesignCommandRunner = okRunner

	return &signedDarwinEngineFixture{
		root:                 root,
		appBundle:            appBundle,
		engineDir:            engineDir,
		libPath:              libPath,
		hostPath:             hostPath,
		signedSHA:            signedSHA,
		art:                  art,
		validBinding:         validBinding,
		verifiedDevIDTargets: &verified,
		okRunner:             okRunner,
	}
}

func TestVerifySignedDarwinEngineBindingPositiveAndCertClass(t *testing.T) {
	fx := setupSignedDarwinEngineFixture(t)

	// 1. Positive supported signed release case -> PASS and enforce Developer ID Application
	//    requirement on app bundle, host executable, and engine dylib.
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err != nil {
		t.Fatalf("expected valid bound Developer ID dylib inside signed .app to pass, got %v", err)
	}
	wantTargets := map[string]int{
		filepath.Clean(fx.appBundle): 1,
		filepath.Clean(fx.hostPath):  1,
		filepath.Clean(fx.libPath):   1,
	}
	gotTargets := map[string]int{}
	for _, target := range *fx.verifiedDevIDTargets {
		gotTargets[filepath.Clean(target)]++
	}
	if len(*fx.verifiedDevIDTargets) != len(wantTargets) || len(gotTargets) != len(wantTargets) {
		t.Fatalf("expected Developer ID Application requirement check on 3 distinct targets (app, host, dylib), got %v", *fx.verifiedDevIDTargets)
	}
	for want, count := range wantTargets {
		if gotTargets[want] != count {
			t.Fatalf("Developer ID target %q verified %d times, want %d (all=%v)", want, gotTargets[want], count, *fx.verifiedDevIDTargets)
		}
	}

	// 1b. Non-Developer-ID signing class (e.g. Apple Development certificate with valid
	//     TeamIdentifier and Timestamp that passes plain --verify --strict) MUST fail
	//     the Apple Developer ID Application code requirement (-R).
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-R" && strings.HasSuffix(args[len(args)-1], "libpw_cpython_wasi.dylib") {
					return []byte("test-requirement: code failed to satisfy specified code requirement(s)"), errors.New("exit status 3")
				}
			}
			return nil, nil
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "Developer ID Application code requirement") {
		t.Fatalf("expected non-Developer-ID certificate class to fail requirement check, got %v", err)
	}
	codesignCommandRunner = fx.okRunner

	// 2. Mandatory Decision 131 negative control: a DIFFERENT signed build from
	//    the EXACT SAME publisher/TeamIdentifier swapped into libpw_cpython_wasi.dylib
	//    MUST fail exact artifact binding BEFORE dlopen!
	otherSignedBytes := writeFakeMachOBytes(t, fx.libPath, 0x99)
	if sha256Hex(otherSignedBytes) == fx.signedSHA {
		t.Fatal("test setup error: swapped build must have distinct digest")
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "bound signed_sha256") {
		t.Fatalf("expected swapped same-publisher build to fail exact signed_sha256 binding, got %v", err)
	}
}

func TestVerifySignedDarwinEngineBindingTrustAndSignatureFailClosed(t *testing.T) {
	fx := setupSignedDarwinEngineFixture(t)

	// 3. Mismatched producer_sha256 in binding -> FAIL CLOSED.
	badProd := fx.validBinding
	badProd.ProducerSHA256 = strings.Repeat("b", 64)
	writeSignedBindingFile(t, fx.engineDir, badProd)
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "producer_sha256") {
		t.Fatalf("expected producer_sha256 mismatch failure, got %v", err)
	}
	writeSignedBindingFile(t, fx.engineDir, fx.validBinding)

	// 4. Missing signed-engine-binding.json -> FAIL CLOSED.
	if err := os.Remove(filepath.Join(fx.engineDir, signedEngineBindingFileName)); err != nil {
		t.Fatalf("remove signed engine binding: %v", err)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "signed engine binding unavailable") {
		t.Fatalf("expected missing binding failure, got %v", err)
	}
	writeSignedBindingFile(t, fx.engineDir, fx.validBinding)

	// 5. hostExecutablePath error -> MUST FAIL CLOSED (never succeed on missing trust info).
	hostExecutablePath = func() (string, error) { return "", errors.New("cannot resolve self") }
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "host executable path unavailable") {
		t.Fatalf("expected hostExecutablePath error to fail closed, got %v", err)
	}
	hostExecutablePath = func() (string, error) { return fx.hostPath, nil }

	// 6. Host codesign inspection error -> MUST FAIL CLOSED.
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "-dvv" && args[1] == fx.hostPath {
			return []byte("code object is not signed at all"), errors.New("exit status 1")
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "host executable codesign -dvv failed") {
		t.Fatalf("expected host codesign inspection failure to fail closed, got %v", err)
	}

	// 7. Tampered enclosing .app bundle seal -> FAIL CLOSED.
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "--verify" && strings.HasSuffix(args[len(args)-1], "Painted Wolf Code.app") {
			return []byte("a sealed resource is missing or invalid"), errors.New("exit status 1")
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "enclosing app bundle") {
		t.Fatalf("expected tampered .app seal failure, got %v", err)
	}

	// 8. Ad-hoc dylib signature -> FAIL CLOSED.
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "-dvv" && strings.HasSuffix(args[1], "libpw_cpython_wasi.dylib") {
			return []byte("Signature=adhoc\nTeamIdentifier=not set\n"), nil
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "non-adhoc Developer ID") {
		t.Fatalf("expected ad-hoc refusal, got %v", err)
	}

	// 9. Mismatched TeamIdentifier between dylib and host -> FAIL CLOSED.
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "-dvv" && strings.HasSuffix(args[1], "libpw_cpython_wasi.dylib") {
			return formatDevIDOutput(args[1], "OTHER99999", "Dec 6, 2026 at 4:20:00 AM"), nil
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
		t.Fatalf("expected TeamIdentifier mismatch failure, got %v", err)
	}

	// 10. Missing secure Timestamp -> FAIL CLOSED.
	codesignCommandRunner = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "-dvv" && strings.HasSuffix(args[1], "libpw_cpython_wasi.dylib") {
			return formatDevIDOutput(args[1], "TEAM123456", ""), nil
		}
		return fx.okRunner(ctx, args...)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "Timestamp") {
		t.Fatalf("expected missing Timestamp failure, got %v", err)
	}
}

func TestVerifySignedDarwinEngineBindingContainmentAndSymlinkControls(t *testing.T) {
	fx := setupSignedDarwinEngineFixture(t)

	// 11. Dylib outside any .app bundle -> FAIL CLOSED.
	looseDir := filepath.Join(fx.root, "loose-engine")
	looseLib := filepath.Join(looseDir, "libpw_cpython_wasi.dylib")
	writeFakeMachOBytes(t, looseLib, 0x01)
	writeSignedBindingFile(t, looseDir, fx.validBinding)
	if err := verifySignedDarwinEngineFile(t.Context(), looseLib, fx.art); err == nil || !strings.Contains(err.Error(), "not enclosed in a macOS .app bundle") {
		t.Fatalf("expected non-.app loose dylib failure, got %v", err)
	}

	// 12. Non-Mach-O and symlink -> FAIL CLOSED.
	notMachO := filepath.Join(fx.engineDir, "not-macho.dylib")
	if err := os.WriteFile(notMachO, []byte("not a mach-o"), 0o644); err != nil {
		t.Fatalf("write non-Mach-O fixture: %v", err)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), notMachO, fx.art); err == nil || !strings.Contains(err.Error(), "not a Mach-O") {
		t.Fatalf("expected non-Mach-O failure, got %v", err)
	}
	linkPath := filepath.Join(fx.engineDir, "link.dylib")
	if err := os.Symlink(fx.libPath, linkPath); err != nil {
		t.Fatalf("symlink dylib fixture: %v", err)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), linkPath, fx.art); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
		t.Fatalf("expected symlink failure, got %v", err)
	}

	// 13. Decision 132 negative control: symlinked parent directory inside
	//     Painted Wolf Code.app/Contents/Resources/... pointing to an external
	//     directory MUST fail closed before load!
	extDir := filepath.Join(fx.root, "external-engine")
	extLib := filepath.Join(extDir, "libpw_cpython_wasi.dylib")
	writeFakeMachOBytes(t, extLib, 0x01)
	writeSignedBindingFile(t, extDir, fx.validBinding)

	escapedApp := filepath.Join(fx.root, "Escaped.app")
	escapedParent := filepath.Join(escapedApp, "Contents", "Resources", "engine-root", "portable-python")
	if err := os.MkdirAll(escapedParent, 0o755); err != nil {
		t.Fatalf("create escaped app parent directory: %v", err)
	}
	escapedEngineLink := filepath.Join(escapedParent, "engine")
	if err := os.Symlink(extDir, escapedEngineLink); err != nil {
		t.Fatalf("symlink escaped engine directory: %v", err)
	}
	escapedLibPath := filepath.Join(escapedEngineLink, "libpw_cpython_wasi.dylib")
	if err := verifySignedDarwinEngineFile(t.Context(), escapedLibPath, fx.art); err == nil || !strings.Contains(err.Error(), "non-symlink directory") {
		t.Fatalf("expected symlinked parent directory escaping .app to fail closed, got %v", err)
	}

	// 14. Dylib inside .app but outside expected sealed engine resource directory -> FAIL CLOSED.
	wrongSubdir := filepath.Join(fx.appBundle, "Contents", "Resources", "other-dir")
	wrongLib := filepath.Join(wrongSubdir, "libpw_cpython_wasi.dylib")
	writeFakeMachOBytes(t, wrongLib, 0x01)
	writeSignedBindingFile(t, wrongSubdir, fx.validBinding)
	if err := verifySignedDarwinEngineFile(t.Context(), wrongLib, fx.art); err == nil || !strings.Contains(err.Error(), "physically resolves outside expected sealed resource directory") {
		t.Fatalf("expected out-of-directory .app dylib to fail closed, got %v", err)
	}

	// 15. Symlinked signed-engine-binding.json pointing outside .app -> FAIL CLOSED.
	extBindingDir := filepath.Join(fx.root, "external-binding")
	if err := os.MkdirAll(extBindingDir, 0o755); err != nil {
		t.Fatalf("create external binding directory: %v", err)
	}
	extBinding := writeSignedBindingFile(t, extBindingDir, fx.validBinding)
	origBindingPath := filepath.Join(fx.engineDir, signedEngineBindingFileName)
	if err := os.Remove(origBindingPath); err != nil {
		t.Fatalf("remove original signed engine binding: %v", err)
	}
	if err := os.Symlink(extBinding, origBindingPath); err != nil {
		t.Fatalf("symlink external signed engine binding: %v", err)
	}
	if err := verifySignedDarwinEngineFile(t.Context(), fx.libPath, fx.art); err == nil || !strings.Contains(err.Error(), "physically resolves outside expected sealed resource directory") {
		t.Fatalf("expected symlinked external signed-engine-binding.json to fail closed, got %v", err)
	}
}

func TestVerifyEngineDirCancelsInFlightCodesign(t *testing.T) {
	fx := setupSignedDarwinEngineFixture(t)

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	codesignCommandRunner = func(ctx context.Context, _ ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return nil, errors.New("test cleanup released blocked codesign runner")
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	safetyCtx, safetyCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer safetyCancel()

	type verifyResult struct {
		libPath string
		err     error
	}
	done := make(chan verifyResult, 1)
	joined := false
	defer func() {
		cancel()
		unblock()
		if !joined {
			<-done
		}
	}()

	go func() {
		libPath, err := VerifyEngineDir(ctx, &BundledEngineManifest{}, fx.engineDir, "darwin", "arm64", fx.art)
		done <- verifyResult{libPath: libPath, err: err}
	}()

	select {
	case <-started:
	case res := <-done:
		joined = true
		t.Fatalf("VerifyEngineDir returned before codesign started: libPath=%q err=%v", res.libPath, res.err)
	case <-safetyCtx.Done():
		t.Fatal("timed out waiting for codesign runner admission")
	}

	cancel()

	var res verifyResult
	select {
	case res = <-done:
		joined = true
	case <-safetyCtx.Done():
		t.Fatal("timed out waiting for VerifyEngineDir to unwind after cancellation")
	}

	if res.libPath != "" {
		t.Fatalf("expected empty libPath on canceled verification, got %q", res.libPath)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("expected context.Canceled from VerifyEngineDir, got %v", res.err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected verification to stop after first canceled codesign call, got %d calls", got)
	}
}
