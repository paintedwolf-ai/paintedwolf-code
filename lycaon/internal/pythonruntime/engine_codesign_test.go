package pythonruntime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeMachO(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	// Little-endian 64-bit Mach-O magic (MH_MAGIC_64 = 0xcffaedfe).
	data := append([]byte{0xcf, 0xfa, 0xed, 0xfe}, make([]byte, 60)...)
	if err := os.WriteFile(p, data, 0o755); err != nil {
		t.Fatalf("write fake Mach-O: %v", err)
	}
	return p
}

func TestVerifySignedDarwinEngineFileAcceptsMatchingDeveloperIDAndRejectsTampering(t *testing.T) {
	dir := t.TempDir()
	libPath := writeFakeMachO(t, dir, "libpw_cpython_wasi.dylib")
	hostPath := writeFakeMachO(t, dir, "pw")

	origRunner := codesignCommandRunner
	origSelf := hostExecutablePath
	t.Cleanup(func() {
		codesignCommandRunner = origRunner
		hostExecutablePath = origSelf
	})
	hostExecutablePath = func() (string, error) { return hostPath, nil }

	devIDOutput := func(team, ts string) []byte {
		var lines []string
		lines = append(lines, "Executable="+libPath)
		lines = append(lines, "Authority=Developer ID Application: Painted Wolf")
		if team != "" {
			lines = append(lines, "TeamIdentifier="+team)
		}
		if ts != "" {
			lines = append(lines, "Timestamp="+ts)
		}
		return []byte(strings.Join(lines, "\n") + "\n")
	}

	// 1. Matching Developer ID TeamIdentifier + secure Timestamp -> PASS
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			return nil, nil
		}
		return devIDOutput("TEAM123456", "Dec 6, 2026 at 4:20:00 AM"), nil
	}
	if err := verifySignedDarwinEngineFile(libPath); err != nil {
		t.Fatalf("expected valid Developer ID dylib to pass, got %v", err)
	}

	// 2. Tampered dylib failing codesign --verify --strict -> FAIL CLOSED
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			return []byte("invalid signature (code or signature have been modified)"), errors.New("exit status 1")
		}
		return devIDOutput("TEAM123456", "Dec 6, 2026 at 4:20:00 AM"), nil
	}
	if err := verifySignedDarwinEngineFile(libPath); err == nil || !strings.Contains(err.Error(), "codesign --verify --strict failed") {
		t.Fatalf("expected strict verify failure, got %v", err)
	}

	// 3. Ad-hoc dylib under Developer ID host -> FAIL CLOSED
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			return nil, nil
		}
		if args[1] == hostPath {
			return devIDOutput("TEAM123456", "Dec 6, 2026 at 4:20:00 AM"), nil
		}
		return []byte("Signature=adhoc\nTeamIdentifier=not set\n"), nil
	}
	if err := verifySignedDarwinEngineFile(libPath); err == nil || !strings.Contains(err.Error(), "non-adhoc Developer ID") {
		t.Fatalf("expected ad-hoc refusal, got %v", err)
	}

	// 4. Mismatched TeamIdentifier -> FAIL CLOSED
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			return nil, nil
		}
		if args[1] == hostPath {
			return devIDOutput("TEAM123456", "Dec 6, 2026 at 4:20:00 AM"), nil
		}
		return devIDOutput("OTHER99999", "Dec 6, 2026 at 4:20:00 AM"), nil
	}
	if err := verifySignedDarwinEngineFile(libPath); err == nil || !strings.Contains(err.Error(), "does not match host") {
		t.Fatalf("expected TeamIdentifier mismatch failure, got %v", err)
	}

	// 5. Missing secure Timestamp -> FAIL CLOSED
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if args[0] == "--verify" {
			return nil, nil
		}
		return devIDOutput("TEAM123456", ""), nil
	}
	if err := verifySignedDarwinEngineFile(libPath); err == nil || !strings.Contains(err.Error(), "Timestamp") {
		t.Fatalf("expected missing Timestamp failure, got %v", err)
	}

	// 6. Non-Mach-O file -> FAIL CLOSED
	notMachO := filepath.Join(dir, "not-macho.dylib")
	if err := os.WriteFile(notMachO, []byte("not a mach-o file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifySignedDarwinEngineFile(notMachO); err == nil || !strings.Contains(err.Error(), "not a Mach-O") {
		t.Fatalf("expected non-Mach-O failure, got %v", err)
	}

	// 7. Symlink -> FAIL CLOSED
	linkPath := filepath.Join(dir, "link.dylib")
	if err := os.Symlink(libPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if err := verifySignedDarwinEngineFile(linkPath); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
		t.Fatalf("expected symlink failure, got %v", err)
	}
}
