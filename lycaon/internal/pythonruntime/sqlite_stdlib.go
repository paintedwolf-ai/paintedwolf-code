package pythonruntime

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/sys"
)

// Assemble the installed module once per verified image. CPython still
// imports its own sqlite3 package normally. No writes to shared images, no
// import hook, no native-engine ABI change. The release binary authenticates
// the extension and the image manifest authenticates the original stdlib.
//
//go:embed sqlite_workspace.py
var sqliteWorkspace []byte

const sqliteModulePath = "python3.12/sqlite3/dbapi2.py"
const sqliteModuleDigest = "7c5c8d98df1f2c50c4062a3be2c0f0499190c179fa4fc281507a1ef763a98f28"

func assembleSQLite(image *verifiedImage, pin *BundledImageSpec) []byte {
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
	return append(append(src, '\n'), sqliteWorkspace...)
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
	// Let wazero handle io.Seeker and io.ReaderAt, including WASI errno
	// conversion. Open flags are checked above since io/fs cannot express them.
	adapter := sysfs.AdaptFS{FS: &sqliteModule{stat: st, source: s.module}}
	return adapter.OpenFile(clean, flag, perm)
}

// sqliteModule exposes one immutable file with the preopen's exact identity.
type sqliteModule struct {
	stat   sys.Stat_t
	source []byte
}

func (m *sqliteModule) Open(name string) (fs.File, error) {
	if name != sqliteModulePath {
		return nil, fs.ErrNotExist
	}
	return &sqliteModuleFile{Reader: bytes.NewReader(m.source), info: m}, nil
}

func (m *sqliteModule) Name() string       { return filepath.Base(sqliteModulePath) }
func (m *sqliteModule) Size() int64        { return m.stat.Size }
func (m *sqliteModule) Mode() fs.FileMode  { return m.stat.Mode }
func (m *sqliteModule) ModTime() time.Time { return time.Unix(0, m.stat.Mtim) }
func (m *sqliteModule) IsDir() bool        { return m.stat.Mode.IsDir() }
func (m *sqliteModule) Sys() any           { return &m.stat }

type sqliteModuleFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *sqliteModuleFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *sqliteModuleFile) Close() error               { return nil }
