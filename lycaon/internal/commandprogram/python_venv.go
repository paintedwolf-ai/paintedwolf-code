package commandprogram

import (
	"os"
	"path/filepath"
	"strings"
)

// ActivePythonVenv captures a trusted active Python virtual environment's
// directory identity at request construction.
type ActivePythonVenv struct {
	RootDir    string
	BinDir     string
	EvalBinDir string
}

// MatchedActiveVenv binds the exact pre-symlink lookup path and underlying
// file/directory identities of an active virtual environment across approval
// and launch.
type MatchedActiveVenv struct {
	RootDir           string
	BinDir            string
	ExecPath          string
	SymlinkTarget     string
	BinDirInfo        os.FileInfo
	EntryInfo         os.FileInfo
	TargetInfo        os.FileInfo
	TargetModTimeUnix int64
	TargetSize        int64
}

// CaptureActivePythonVenv captures a trusted active virtual environment from
// lookupEnv while isolating distinct worker branch scopes from main checkout
// environments. venvBinDir is the platform-resolved executable directory name
// inside the virtual environment.
func CaptureActivePythonVenv(lookupEnv func(string) (string, bool), workerBranchRoot string, rootPaths []string, venvBinDir string) *ActivePythonVenv {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	raw, ok := lookupEnv("VIRTUAL_ENV")
	raw = strings.TrimSpace(raw)
	if !ok || raw == "" || !filepath.IsAbs(raw) {
		return nil
	}
	rootDir := filepath.Clean(raw)
	if info, err := os.Stat(rootDir); err != nil || !info.IsDir() {
		return nil
	}
	// Distinct worker scope guard: when running inside an isolated worker branch,
	// do not inherit a VIRTUAL_ENV that lives inside a different project root.
	if workerRoot := strings.TrimSpace(workerBranchRoot); workerRoot != "" {
		if !PathWithinDir(rootDir, workerRoot) {
			for _, r := range rootPaths {
				if r != "" && !SameEvalDir(r, workerRoot) && PathWithinDir(rootDir, r) {
					return nil
				}
			}
		}
	}
	binName := strings.TrimSpace(venvBinDir)
	if binName == "" {
		binName = "bin"
	}
	binDir := filepath.Join(rootDir, binName)
	if info, err := os.Stat(binDir); err != nil || !info.IsDir() {
		return nil
	}
	return &ActivePythonVenv{
		RootDir:    rootDir,
		BinDir:     binDir,
		EvalBinDir: EvalExistingDir(binDir),
	}
}

// MatchLookup checks whether lookupPath resides in v's bin directory before
// resolving interpreter symlinks and captures its file/directory identities.
func (v *ActivePythonVenv) MatchLookup(lookupPath string) (*MatchedActiveVenv, bool) {
	if v == nil || lookupPath == "" {
		return nil, false
	}
	if EvalExistingDir(filepath.Dir(lookupPath)) != v.EvalBinDir {
		return nil, false
	}
	binDirInfo, err := os.Stat(v.BinDir)
	if err != nil {
		return nil, false
	}
	entryInfo, err := os.Lstat(lookupPath)
	if err != nil {
		return nil, false
	}
	targetInfo, err := os.Stat(lookupPath)
	if err != nil {
		return nil, false
	}
	target, _ := os.Readlink(lookupPath)
	return &MatchedActiveVenv{
		RootDir:           v.RootDir,
		BinDir:            v.BinDir,
		ExecPath:          lookupPath,
		SymlinkTarget:     target,
		BinDirInfo:        binDirInfo,
		EntryInfo:         entryInfo,
		TargetInfo:        targetInfo,
		TargetModTimeUnix: targetInfo.ModTime().UnixNano(),
		TargetSize:        targetInfo.Size(),
	}, true
}

// VerifyUnchanged revalidates the selected path and venv directory identities
// directly without performing a second PATH lookup.
func (m *MatchedActiveVenv) VerifyUnchanged() (string, bool) {
	if m == nil {
		return "", true
	}
	binDirInfo, err := os.Stat(m.BinDir)
	if err != nil {
		return "active Python virtual environment disappeared while awaiting approval", false
	}
	entryInfo, err := os.Lstat(m.ExecPath)
	if err != nil {
		return "active Python interpreter disappeared while awaiting approval", false
	}
	targetInfo, err := os.Stat(m.ExecPath)
	if err != nil {
		return "active Python interpreter target disappeared while awaiting approval", false
	}
	target, _ := os.Readlink(m.ExecPath)
	if target != m.SymlinkTarget ||
		!os.SameFile(binDirInfo, m.BinDirInfo) ||
		!os.SameFile(entryInfo, m.EntryInfo) ||
		!os.SameFile(targetInfo, m.TargetInfo) ||
		targetInfo.ModTime().UnixNano() != m.TargetModTimeUnix ||
		targetInfo.Size() != m.TargetSize {
		return "active Python interpreter or environment identity changed while awaiting approval", false
	}
	return "", true
}

func EvalExistingDir(dir string) string {
	cleaned := filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func SameEvalDir(a, b string) bool {
	return EvalExistingDir(a) == EvalExistingDir(b)
}

func PathWithinDir(target, dir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	evalDir := EvalExistingDir(dir)
	evalTarget := evalPathParent(target)
	rel, err := filepath.Rel(evalDir, evalTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func evalPathParent(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(cleaned)
	if parent == cleaned {
		return cleaned
	}
	return filepath.Join(evalPathParent(parent), filepath.Base(cleaned))
}

func IsSessionScratchPath(absPath, scratchDir string) bool {
	if strings.TrimSpace(absPath) == "" || strings.TrimSpace(scratchDir) == "" {
		return false
	}
	return PathWithinDir(absPath, scratchDir)
}
