package pythonruntime

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/enginepaths"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// Assemble the installed module once per verified image. CPython still
// imports its own sqlite3 package normally. No writes to shared images, no
// import hook, no native-engine ABI change. The release binary authenticates
// the extension and the image manifest authenticates the original stdlib.
//
//go:embed sqlite_workspace.py
var sqliteWorkspace []byte

// WorkspaceFetchLimit bounds one SQLite fetch in the host and its bundled client.
const WorkspaceFetchLimit = 32

const sqliteModulePath = "python3.12/" + DatabaseModule + "/dbapi2.py"
const sqliteModuleDigest = "7c5c8d98df1f2c50c4062a3be2c0f0499190c179fa4fc281507a1ef763a98f28"

// sqliteWords is the pack's text for the module's exceptions as one Python
// assignment. A JSON object of strings is also a Python literal.
func sqliteWords() ([]byte, error) {
	data, err := config.Read(config.WorkspacePythonText)
	if err != nil {
		return nil, err
	}
	var words map[string]string
	if err := config.DecodeYAML(data, &words); err != nil {
		return nil, fmt.Errorf("parse %s: %w", config.WorkspacePythonText, err)
	}
	literal, err := json.Marshal(words)
	if err != nil {
		return nil, err
	}
	return slices.Concat([]byte("\n_words = "), literal, []byte("\n")), nil
}

func assembleSQLite(image *verifiedImage, pin *BundledImageSpec, words []byte) []byte {
	if image == nil || image.manifest == nil || pin == nil || pin.ImageID != image.manifest.ImageID {
		return nil
	}
	// The runtime already verified the full image tree. Bind its manifest
	// to the engine pin without rescanning the installed package trees.
	digest, err := HashFile(filepath.Join(image.imageDir, "image-manifest.json"))
	if err != nil || !strings.EqualFold(digest, pin.ManifestSHA256) {
		return nil
	}
	p, err := resolveInsideDir(image.imageDir, image.manifest.Interpreter.StdlibPath+"/"+sqliteModulePath)
	if err != nil {
		return nil
	}
	// #nosec G304 -- resolved inside the verified interpreter image.
	src, err := os.ReadFile(p)
	sum := sha256.Sum256(src)
	if err != nil || hex.EncodeToString(sum[:]) != sqliteModuleDigest {
		return nil
	}
	protocol := fmt.Sprintf("\n_namespace = %s\n_fetch_limit = %d\n", strconv.Quote(enginepaths.DatabaseVariablePattern), WorkspaceFetchLimit)
	return slices.Concat(src, words, []byte(protocol), sqliteWorkspace)
}

type sqliteStdlib struct {
	experimentalsys.FS
	module []byte
}

func sqliteBytecode(p string) bool {
	return strings.HasPrefix(p, "python3.12/sqlite3/__pycache__/dbapi2.")
}

func (s sqliteStdlib) moduleStat(p string, stat sys.Stat_t, errno experimentalsys.Errno) (sys.Stat_t, experimentalsys.Errno) {
	clean := cleanGuestRelPath(p)
	if clean == sqliteModulePath {
		stat.Size = int64(len(s.module))
	}
	if sqliteBytecode(clean) {
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	return stat, errno
}
func (s sqliteStdlib) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	st, e := s.FS.Stat(p)
	return s.moduleStat(p, st, e)
}
func (s sqliteStdlib) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	st, e := s.FS.Lstat(p)
	return s.moduleStat(p, st, e)
}

func (s sqliteStdlib) OpenFile(p string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	clean := cleanGuestRelPath(p)
	if sqliteBytecode(clean) {
		return nil, experimentalsys.ENOENT
	}
	if clean != sqliteModulePath {
		return s.FS.OpenFile(p, flag, perm)
	}
	if flag&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC|experimentalsys.O_APPEND) != 0 {
		return nil, experimentalsys.EROFS
	}
	st, e := s.Stat(p)
	if e != 0 {
		return nil, e
	}
	return &sqliteModuleFile{reader: bytes.NewReader(s.module), stat: st}, 0
}

// sqliteModuleFile exposes one immutable file with the preopen's exact identity.
type sqliteModuleFile struct {
	experimentalsys.UnimplementedFile
	reader *bytes.Reader
	stat   sys.Stat_t
}

func (f *sqliteModuleFile) Dev() (uint64, experimentalsys.Errno)    { return f.stat.Dev, 0 }
func (f *sqliteModuleFile) Ino() (sys.Inode, experimentalsys.Errno) { return f.stat.Ino, 0 }
func (f *sqliteModuleFile) IsDir() (bool, experimentalsys.Errno)    { return false, 0 }
func (f *sqliteModuleFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return f.stat, 0
}

func (f *sqliteModuleFile) Read(buf []byte) (int, experimentalsys.Errno) {
	n, err := f.reader.Read(buf)
	if errors.Is(err, io.EOF) {
		return n, 0
	}
	return n, experimentalsys.UnwrapOSError(err)
}

func (f *sqliteModuleFile) Pread(buf []byte, off int64) (int, experimentalsys.Errno) {
	if off < 0 {
		return 0, experimentalsys.EINVAL
	}
	n, err := f.reader.ReadAt(buf, off)
	if errors.Is(err, io.EOF) {
		return n, 0
	}
	return n, experimentalsys.UnwrapOSError(err)
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (f *sqliteModuleFile) Seek(offset int64, whence int) (int64, experimentalsys.Errno) {
	pos, err := f.reader.Seek(offset, whence)
	if err != nil {
		return 0, experimentalsys.EINVAL
	}
	return pos, 0
}

func (f *sqliteModuleFile) Close() experimentalsys.Errno { return 0 }
