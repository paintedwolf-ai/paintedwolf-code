package pythonruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythonnative"
)

const (
	signedEngineBindingFileName = "signed-engine-binding.json"
	maxSignedBindingBytes       = 4096
	sealedEngineRelDir          = "Contents/Resources/engine-root/portable-python/engine"

	// developerIDApplicationRequirement is Apple's documented TN3127 code
	// signing requirement for the Developer ID Application certificate class:
	// Apple root anchor + Developer ID Certification Authority intermediate
	// (OID 1.2.840.113635.100.6.2.6) + Developer ID Application leaf
	// (OID 1.2.840.113635.100.6.1.13).
	developerIDApplicationRequirement = `anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] /* exists */ and certificate leaf[field.1.2.840.113635.100.6.1.13] /* exists */`
)

// signedEngineBinding binds the packaging-time Developer ID signed dylib digest
// to the immutable pinned producer digest. It lives beside the dylib inside
// Painted Wolf Code.app/Contents/Resources/engine-root/portable-python/engine/
// and is sealed into the enclosing .app bundle's CodeResources.
type signedEngineBinding struct {
	SchemaVersion     int    `json:"schema_version"`
	LibraryName       string `json:"library_name"`
	ProducerSHA256    string `json:"producer_sha256"`
	ProducerSizeBytes int64  `json:"producer_size_bytes"`
	SignedSHA256      string `json:"signed_sha256"`
	SignedSizeBytes   int64  `json:"signed_size_bytes"`
}

// Optional test seams for codesign invocation and host executable resolution.
var (
	codesignCommandRunner func(ctx context.Context, args ...string) ([]byte, error)
	hostExecutablePath    func() (string, error)
)

func runCodesign(ctx context.Context, args ...string) ([]byte, error) {
	if codesignCommandRunner != nil {
		return codesignCommandRunner(ctx, args...)
	}
	return pythonnative.RunCodesign(ctx, args...)
}

func resolveHostExecutablePath() (string, error) {
	if hostExecutablePath != nil {
		return hostExecutablePath()
	}
	return os.Executable()
}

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

func requireDeveloperIDSignature(ctx context.Context, label, target string) (codesignInfo, error) {
	if out, err := runCodesign(ctx, "--verify", "--strict", "-R", "="+developerIDApplicationRequirement, target); err != nil {
		return codesignInfo{}, fmt.Errorf("%s failed Developer ID Application code requirement verification: %w (%s)", label, err, bytes.TrimSpace(out))
	}
	out, err := runCodesign(ctx, "-dvv", target)
	if err != nil {
		return codesignInfo{}, fmt.Errorf("%s codesign -dvv failed: %w (%s)", label, err, bytes.TrimSpace(out))
	}
	sig := parseCodesignInfo(out)
	if sig.Adhoc || sig.TeamID == "" || sig.Timestamp == "" {
		return codesignInfo{}, fmt.Errorf("%s lacks non-adhoc Developer ID signature with TeamIdentifier and secure Timestamp", label)
	}
	return sig, nil
}

func enclosingAppBundle(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(abs)
	for {
		parent := filepath.Dir(dir)
		if filepath.Base(dir) == "Contents" && strings.HasSuffix(parent, ".app") {
			return parent, nil
		}
		if parent == dir {
			return "", fmt.Errorf("signed engine artifact is not enclosed in a macOS .app bundle: %s", path)
		}
		dir = parent
	}
}

// verifyNoSymlinkComponents ensures no directory component from bundleRoot down
// through relDir is a symlink, preventing intra-bundle or cross-bundle symlink
// redirection inside the sealed .app tree.
func verifyNoSymlinkComponents(bundleRoot, relDir string) error {
	cur := bundleRoot
	for _, part := range strings.Split(relDir, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("sealed bundle directory component unavailable (%s): %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("sealed bundle directory component must be a real non-symlink directory: %s", cur)
		}
	}
	return nil
}

// resolveSealedEnginePaths verifies physical containment for both the engine
// library and its sibling signed-engine-binding.json inside the enclosing
// macOS .app bundle's sealed resource directory
// (<appBundle>/Contents/Resources/engine-root/portable-python/engine),
// rejecting any symlinked parent or leaf that escapes the sealed bundle.
func resolveSealedEnginePaths(libPath, bindingPath string) (appBundle, realLib, realBinding string, err error) {
	absLib, err := filepath.Abs(libPath)
	if err != nil {
		return "", "", "", err
	}
	absBinding, err := filepath.Abs(bindingPath)
	if err != nil {
		return "", "", "", err
	}

	// Ensure the lexical .app bundle path itself has no symlinked parents under Contents/.
	lexicalBundle, err := enclosingAppBundle(absLib)
	if err != nil {
		return "", "", "", err
	}
	if err := verifyNoSymlinkComponents(lexicalBundle, sealedEngineRelDir); err != nil {
		return "", "", "", err
	}

	// Physically canonicalize the bundle root, expected sealed resource directory,
	// engine library, and binding manifest via fspath.CanonicalExistingPath.
	canonBundle, ok := fspath.CanonicalExistingPath(lexicalBundle)
	if !ok || !strings.HasSuffix(canonBundle, ".app") {
		return "", "", "", fmt.Errorf("cannot resolve canonical physical path for enclosing .app bundle: %s", lexicalBundle)
	}
	expectedEngineDir := canonBundle + "/" + sealedEngineRelDir
	canonEngineDir, ok := fspath.CanonicalExistingPath(filepath.FromSlash(expectedEngineDir))
	if !ok || canonEngineDir != expectedEngineDir {
		return "", "", "", fmt.Errorf("sealed engine resource directory physically resolves outside enclosing .app bundle: %s", expectedEngineDir)
	}

	canonLib, ok := fspath.CanonicalExistingPath(absLib)
	if !ok {
		return "", "", "", fmt.Errorf("cannot resolve canonical physical path for signed engine library: %s", libPath)
	}
	if filepath.ToSlash(filepath.Dir(filepath.FromSlash(canonLib))) != expectedEngineDir {
		return "", "", "", fmt.Errorf("signed engine library %s physically resolves outside expected sealed resource directory %s", canonLib, expectedEngineDir)
	}

	if _, err := os.Lstat(absBinding); err != nil {
		return "", "", "", fmt.Errorf("signed engine binding unavailable: %w", err)
	}
	canonBinding, ok := fspath.CanonicalExistingPath(absBinding)
	if !ok {
		return "", "", "", fmt.Errorf("cannot resolve canonical physical path for signed engine binding: %s", bindingPath)
	}
	if canonBinding != expectedEngineDir+"/"+signedEngineBindingFileName {
		return "", "", "", fmt.Errorf("signed engine binding %s physically resolves outside expected sealed resource directory %s", canonBinding, expectedEngineDir)
	}

	return filepath.FromSlash(canonBundle), filepath.FromSlash(canonLib), filepath.FromSlash(canonBinding), nil
}

func loadSignedEngineBinding(path string) (*signedEngineBinding, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("signed engine binding unavailable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("signed engine binding must be a regular non-symlink file: %s", path)
	}
	if info.Size() <= 0 || info.Size() > maxSignedBindingBytes {
		return nil, fmt.Errorf("signed engine binding size %d out of bounds", info.Size())
	}
	// #nosec G304 -- fixed sibling filename inside the verified engine directory.
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var b signedEngineBinding
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("decode signed engine binding: %w", err)
	}
	if b.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported signed engine binding schema_version %d", b.SchemaVersion)
	}
	if !isLowerHexLen(b.ProducerSHA256, 64) || !isLowerHexLen(b.SignedSHA256, 64) {
		return nil, errors.New("signed engine binding contains invalid sha256 digest")
	}
	if b.ProducerSizeBytes <= 0 || b.SignedSizeBytes <= 0 {
		return nil, errors.New("signed engine binding contains non-positive size")
	}
	return &b, nil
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

// verifySignedDarwinEngineFile enforces exact pre-load artifact binding for a
// Developer ID signed macOS libpw_cpython_wasi.dylib whose whole-file SHA-256
// differs from the immutable producer pin:
//  1. Regular, non-symlink Mach-O file within maxEngineArtifactBytes.
//  2. Sibling signed-engine-binding.json binds the exact producer pin
//     (art.SHA256, art.Bytes) to the exact post-sign dylib bytes
//     (SignedSHA256, SignedSizeBytes) — rejecting any different signed build
//     even from the exact same publisher.
//  3. Both the dylib and signed-engine-binding.json are sealed inside an
//     enclosing .app bundle passing `codesign --verify --strict --deep`.
//  4. Host executable, enclosing .app bundle, and dylib all carry non-adhoc
//     Developer ID signatures with secure Timestamps and the exact same
//     TeamIdentifier; any missing trust information fails closed.
func verifySignedDarwinEngineFile(ctx context.Context, path string, art *EngineReleaseArtifact) error {
	if art == nil {
		return errors.New("missing pinned native engine artifact metadata")
	}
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

	// 1. Verify physical containment of both the dylib and sibling binding inside
	//    the enclosing .app bundle's sealed resource directory before reading.
	bindingPath := filepath.Join(filepath.Dir(path), signedEngineBindingFileName)
	appBundle, realLib, realBinding, err := resolveSealedEnginePaths(path, bindingPath)
	if err != nil {
		return err
	}

	// 2. Exact pre-load binding between pinned producer digest and post-sign dylib bytes.
	binding, err := loadSignedEngineBinding(realBinding)
	if err != nil {
		return err
	}
	if binding.LibraryName != art.LibraryName {
		return fmt.Errorf("signed engine binding library_name %q != expected %q", binding.LibraryName, art.LibraryName)
	}
	if !strings.EqualFold(binding.ProducerSHA256, art.SHA256) {
		return fmt.Errorf("signed engine binding producer_sha256 %s != pinned %s", binding.ProducerSHA256, art.SHA256)
	}
	if art.Bytes > 0 && binding.ProducerSizeBytes != art.Bytes {
		return fmt.Errorf("signed engine binding producer_size_bytes %d != pinned %d", binding.ProducerSizeBytes, art.Bytes)
	}
	if info.Size() != binding.SignedSizeBytes {
		return fmt.Errorf("signed engine library size %d != bound signed_size_bytes %d", info.Size(), binding.SignedSizeBytes)
	}
	actualSHA, err := HashFile(realLib)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actualSHA, binding.SignedSHA256) {
		return fmt.Errorf("signed engine library sha256 %s != bound signed_sha256 %s", actualSHA, binding.SignedSHA256)
	}

	// 3. Authenticate the enclosing .app bundle seal (covers signed-engine-binding.json + dylib).
	if out, err := runCodesign(ctx, "--verify", "--strict", "--deep", appBundle); err != nil {
		return fmt.Errorf("enclosing app bundle codesign --verify --strict --deep failed: %w (%s)", err, bytes.TrimSpace(out))
	}
	appSig, err := requireDeveloperIDSignature(ctx, "enclosing app bundle", appBundle)
	if err != nil {
		return err
	}

	// 4. Authenticate the running host executable (fail closed on ANY error).
	selfPath, err := resolveHostExecutablePath()
	if err != nil || strings.TrimSpace(selfPath) == "" {
		return fmt.Errorf("host executable path unavailable for trust verification: %w", err)
	}
	hostSig, err := requireDeveloperIDSignature(ctx, "host executable", selfPath)
	if err != nil {
		return err
	}

	// 5. Authenticate the physically resolved dylib itself and require 3-way TeamIdentifier equality.
	if out, err := runCodesign(ctx, "--verify", "--strict", realLib); err != nil {
		return fmt.Errorf("codesign --verify --strict failed: %w (%s)", err, bytes.TrimSpace(out))
	}
	libSig, err := requireDeveloperIDSignature(ctx, "python engine library", realLib)
	if err != nil {
		return err
	}
	if appSig.TeamID != hostSig.TeamID {
		return fmt.Errorf("enclosing app TeamIdentifier %q != host %q", appSig.TeamID, hostSig.TeamID)
	}
	if libSig.TeamID != hostSig.TeamID {
		return fmt.Errorf("python engine library TeamIdentifier %q != host %q", libSig.TeamID, hostSig.TeamID)
	}
	return nil
}
