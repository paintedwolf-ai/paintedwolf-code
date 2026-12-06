package pythonruntime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// codesignCommandRunner invokes Apple's codesign tool; overridden in unit tests.
var (
	codesignCommandRunner = func(args ...string) ([]byte, error) {
		if runtime.GOOS != "darwin" {
			return nil, errors.New("codesign verification is only supported on darwin")
		}
		// #nosec G204 -- fixed absolute system binary /usr/bin/codesign with validated arguments.
		return exec.Command("/usr/bin/codesign", args...).CombinedOutput()
	}
	hostExecutablePath = os.Executable
)

type codesignInfo struct {
	Adhoc     bool
	TeamID    string
	Timestamp string
}

func parseCodesignInfo(output []byte) codesignInfo {
	var info codesignInfo
	for _, raw := range strings.Split(string(output), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "Signature=adhoc":
			info.Adhoc = true
		case strings.HasPrefix(line, "TeamIdentifier="):
			val := strings.TrimSpace(strings.TrimPrefix(line, "TeamIdentifier="))
			if val != "" && val != "not set" {
				info.TeamID = val
			}
		case strings.HasPrefix(line, "Timestamp="):
			info.Timestamp = strings.TrimSpace(strings.TrimPrefix(line, "Timestamp="))
		}
	}
	return info
}

func isMachOHeader(path string) error {
	// #nosec G304 -- path is the verified regular engine dylib inside the bundle.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var buf [4]byte
	if _, err := f.Read(buf[:]); err != nil {
		return fmt.Errorf("read Mach-O header: %w", err)
	}
	magic := binary.BigEndian.Uint32(buf[:])
	switch magic {
	case 0xfeedface, 0xcefaedfe, 0xfeedfacf, 0xcffaedfe, 0xcafebabe, 0xbebafeca:
		return nil
	default:
		return fmt.Errorf("file is not a Mach-O binary (magic=0x%08x)", magic)
	}
}

// verifySignedDarwinEngineFile validates a macOS libpw_cpython_wasi.dylib whose
// whole-file SHA-256 changed after Developer ID or ad-hoc codesign replaced its
// LC_CODE_SIGNATURE load command. Integrity is preserved by requiring:
//  1. Regular, non-symlink Mach-O file within maxEngineArtifactBytes.
//  2. Strict OS code signature verification (`codesign --verify --strict`).
//  3. When the running host binary carries a Developer ID TeamIdentifier, the
//     dylib MUST be non-adhoc, carry a secure Timestamp, and match the host's
//     exact TeamIdentifier.
func verifySignedDarwinEngineFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("engine artifact must be a regular non-symlink file: %s", path)
	}
	if info.Size() <= 0 || info.Size() > maxEngineArtifactBytes {
		return fmt.Errorf("engine artifact %s size %d out of bounds", path, info.Size())
	}
	if err := isMachOHeader(path); err != nil {
		return err
	}
	if out, err := codesignCommandRunner("--verify", "--strict", path); err != nil {
		return fmt.Errorf("codesign --verify --strict failed: %w (%s)", err, bytes.TrimSpace(out))
	}
	libOut, err := codesignCommandRunner("-dvv", path)
	if err != nil {
		return fmt.Errorf("codesign -dvv failed: %w (%s)", err, bytes.TrimSpace(libOut))
	}
	libSig := parseCodesignInfo(libOut)

	// Only a real certificate-signed binary with a TeamIdentifier and secure
	// timestamp may satisfy the post-codesign darwin check; ad-hoc signatures
	// must match the exact pinned producer SHA-256 in verifyEngineFile().
	if libSig.Adhoc || libSig.TeamID == "" || libSig.Timestamp == "" {
		return fmt.Errorf("signed darwin engine library requires non-adhoc Developer ID signature with TeamIdentifier and secure Timestamp")
	}

	// If the running host binary is Developer ID signed, enforce exact TeamID
	// binding.
	if selfPath, err := hostExecutablePath(); err == nil && strings.TrimSpace(selfPath) != "" {
		if hostOut, err := codesignCommandRunner("-dvv", selfPath); err == nil {
			hostSig := parseCodesignInfo(hostOut)
			if !hostSig.Adhoc && hostSig.TeamID != "" {
				if libSig.TeamID != hostSig.TeamID {
					return fmt.Errorf("python engine library TeamIdentifier %q does not match host %q", libSig.TeamID, hostSig.TeamID)
				}
			}
		}
	}
	return nil
}
