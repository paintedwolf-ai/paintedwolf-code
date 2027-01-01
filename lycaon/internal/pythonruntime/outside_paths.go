package pythonruntime

import (
	"crypto/sha256"
	"io/fs"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

const (
	// MaxOutsidePathSamples bounds the distinct refused outside paths retained
	// per tool invocation in first-seen order.
	MaxOutsidePathSamples = 8

	// MaxOutsidePathAttempts is the saturating 32-bit positive counter ceiling.
	MaxOutsidePathAttempts int32 = math.MaxInt32

	// maxRetainedRawOutsidePathBytes caps the raw guest path retained before
	// invocation-level screening so adversarial inputs cannot bloat host memory.
	maxRetainedRawOutsidePathBytes = 4096
)

// OutsidePathSample records one distinct path refused by the catch-all root
// filesystem after view activation. When Withheld is true, the raw path
// exceeded maxRetainedRawOutsidePathBytes and was withheld without truncation
// so no partial protected value can escape screening.
type OutsidePathSample struct {
	Path     string
	PathID   [32]byte
	Withheld bool
}

// OutsidePathSummary aggregates post-activation outside-path denials for one
// execution or a merged sequence of managed executions within a single call.
type OutsidePathSummary struct {
	Attempts   int32
	Samples    []OutsidePathSample
	HasOmitted bool

	// Looked holds the outside paths that the submitted code itself looked for
	// and was told are absent. A library's own looks are not among them.
	Looked        []OutsidePathSample
	LookedOmitted bool
}

// Empty reports whether nothing outside was refused or looked for.
func (s *OutsidePathSummary) Empty() bool {
	return s == nil || s.Attempts <= 0 && len(s.Looked) == 0
}

// Clone returns a deep copy of s, or nil when s is empty.
func (s *OutsidePathSummary) Clone() *OutsidePathSummary {
	if s.Empty() {
		return nil
	}
	return &OutsidePathSummary{
		Attempts:      s.Attempts,
		Samples:       slices.Clone(s.Samples),
		HasOmitted:    s.HasOmitted,
		Looked:        slices.Clone(s.Looked),
		LookedOmitted: s.LookedOmitted,
	}
}

// MergeOutsidePathSummaries combines two summaries in execution order,
// saturating Attempts at MaxOutsidePathAttempts and retaining up to
// MaxOutsidePathSamples distinct samples of each kind by PathID in first-seen
// order.
func MergeOutsidePathSummaries(a, b *OutsidePathSummary) *OutsidePathSummary {
	if a.Empty() {
		return b.Clone()
	}
	if b.Empty() {
		return a.Clone()
	}
	out := a.Clone()
	out.Attempts = addSaturatingInt32(a.Attempts, b.Attempts)
	out.HasOmitted = a.HasOmitted || b.HasOmitted
	out.LookedOmitted = a.LookedOmitted || b.LookedOmitted
	for _, sample := range b.Samples {
		out.Samples, out.HasOmitted = addOutsideSample(out.Samples, sample, out.HasOmitted)
	}
	for _, sample := range b.Looked {
		out.Looked, out.LookedOmitted = addOutsideSample(out.Looked, sample, out.LookedOmitted)
	}
	return out
}

// addOutsideSample keeps a path once, up to the bound, and reports whether any
// was left out.
func addOutsideSample(samples []OutsidePathSample, sample OutsidePathSample, omitted bool) ([]OutsidePathSample, bool) {
	if slices.ContainsFunc(samples, func(other OutsidePathSample) bool { return other.PathID == sample.PathID }) {
		return samples, omitted
	}
	if len(samples) >= MaxOutsidePathSamples {
		return samples, true
	}
	return append(samples, sample), omitted
}

func outsideSample(normalized string) OutsidePathSample {
	sample := OutsidePathSample{PathID: sha256.Sum256([]byte(normalized))}
	if len(normalized) > maxRetainedRawOutsidePathBytes {
		sample.Withheld = true
		return sample
	}
	sample.Path = normalized
	return sample
}

func addSaturatingInt32(a, b int32) int32 {
	if a <= 0 {
		if b <= 0 {
			return 0
		}
		return b
	}
	if b <= 0 {
		return a
	}
	if int64(a)+int64(b) >= int64(MaxOutsidePathAttempts) {
		return MaxOutsidePathAttempts
	}
	return a + b
}

// OutsidePathRecorder collects post-activation denials from the refusing root
// filesystem. It subscribes to ViewGate so bootstrap startup probes produce
// zero recorded observations.
type OutsidePathRecorder struct {
	active atomic.Bool

	mu      sync.Mutex
	summary OutsidePathSummary
	// lastLook is the outside path that was last found absent.
	lastLook string
}

// NewOutsidePathRecorder constructs a recorder subscribed to gate's one-way
// activation. When gate is nil, recording remains inactive.
func NewOutsidePathRecorder(gate *ViewGate) *OutsidePathRecorder {
	r := &OutsidePathRecorder{}
	if gate != nil {
		gate.OnActivate(func() {
			r.active.Store(true)
		})
	}
	return r
}

// Active reports whether post-activation recording is enabled.
func (r *OutsidePathRecorder) Active() bool {
	return r != nil && r.active.Load()
}

// Record records one denied outside-path operation if the recorder is active.
func (r *OutsidePathRecorder) Record(rawPath string) {
	if r == nil || !r.active.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary.Attempts = addSaturatingInt32(r.summary.Attempts, 1)
	r.summary.Samples, r.summary.HasOmitted = addOutsideSample(r.summary.Samples, outsideSample(normalizeOutsideGuestPath(rawPath)), r.summary.HasOmitted)
}

// look notes that an outside path was found absent.
func (r *OutsidePathRecorder) look(rawPath string) {
	if !r.Active() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastLook = normalizeOutsideGuestPath(rawPath)
}

// looked records the last look as the submitted code's own. The bootstrap says
// so right after the look, and a path that was not just looked for outside is
// none.
func (r *OutsidePathRecorder) looked(rawPath string) {
	if !r.Active() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := normalizeOutsideGuestPath(rawPath)
	if r.lastLook == "" || r.lastLook != p {
		return
	}
	r.lastLook = ""
	r.summary.Looked, r.summary.LookedOmitted = addOutsideSample(r.summary.Looked, outsideSample(p), r.summary.LookedOmitted)
}

// Summary returns a snapshot of what was recorded, or nil if nothing was.
func (r *OutsidePathRecorder) Summary() *OutsidePathSummary {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.summary.Clone()
}

func normalizeOutsideGuestPath(raw string) string {
	if raw == "" || raw == "." || raw == "/" {
		return "/"
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(raw, "/"))
	if cleaned == "" {
		return "/"
	}
	return cleaned
}

// refusingRootFS is mounted at "/" only when the invocation has no slash
// document attachment. Before view activation it supplies minimal preopen
// directory metadata without enumeration and records nothing. After activation
// a look at a path finds nothing there and counts only if the submitted code
// asked, because libraries probe for optional programs and files. Every open,
// listing or change is refused with EACCES and recorded once.
type refusingRootFS struct {
	experimentalsys.UnimplementedFS
	recorder *OutsidePathRecorder
}

func newRefusingRootFS(recorder *OutsidePathRecorder) *refusingRootFS {
	return &refusingRootFS{recorder: recorder}
}

func (f *refusingRootFS) active() bool {
	return f != nil && f.recorder != nil && f.recorder.Active()
}

func (f *refusingRootFS) record(p string) {
	if f != nil && f.recorder != nil {
		f.recorder.Record(p)
	}
}

func (f *refusingRootFS) OpenFile(p string, flag experimentalsys.Oflag, _ fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if !f.active() {
		rel := cleanGuestRelPath(p)
		isWrite := flag&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC|experimentalsys.O_APPEND) != 0
		if rel == "." && !isWrite {
			return &refusingRootDirFile{fs: f}, 0
		}
		if isWrite {
			return nil, experimentalsys.EACCES
		}
		return nil, experimentalsys.ENOENT
	}
	f.record(p)
	return nil, experimentalsys.EACCES
}

func (f *refusingRootFS) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if !f.active() {
		if cleanGuestRelPath(p) == "." {
			return refusingRootStat(), 0
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	f.recorder.look(p)
	return sys.Stat_t{}, experimentalsys.ENOENT
}

func (f *refusingRootFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if !f.active() {
		if cleanGuestRelPath(p) == "." {
			return refusingRootStat(), 0
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	f.recorder.look(p)
	return sys.Stat_t{}, experimentalsys.ENOENT
}

func (f *refusingRootFS) Mkdir(p string, _ fs.FileMode) experimentalsys.Errno {
	f.record(p)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Unlink(p string) experimentalsys.Errno {
	f.record(p)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Rmdir(p string) experimentalsys.Errno {
	f.record(p)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Rename(from, to string) experimentalsys.Errno {
	target := from
	if target == "" {
		target = to
	}
	f.record(target)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Readlink(p string) (string, experimentalsys.Errno) {
	if !f.active() {
		return "", experimentalsys.ENOENT
	}
	return "", experimentalsys.EACCES
}

func (f *refusingRootFS) Symlink(_, linkName string) experimentalsys.Errno {
	f.record(linkName)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Link(oldName, newName string) experimentalsys.Errno {
	target := oldName
	if target == "" {
		target = newName
	}
	f.record(target)
	return experimentalsys.EACCES
}

func (f *refusingRootFS) Utimens(p string, _, _ int64) experimentalsys.Errno {
	f.record(p)
	return experimentalsys.EACCES
}

func refusingRootStat() sys.Stat_t {
	return sys.Stat_t{Dev: 5, Ino: 1, Mode: fs.ModeDir | 0o555, Nlink: 1}
}

type refusingRootDirFile struct {
	experimentalsys.UnimplementedFile
	fs *refusingRootFS
}

func (refusingRootDirFile) Dev() (uint64, experimentalsys.Errno)    { return 5, 0 }
func (refusingRootDirFile) Ino() (sys.Inode, experimentalsys.Errno) { return 1, 0 }
func (refusingRootDirFile) IsDir() (bool, experimentalsys.Errno)    { return true, 0 }
func (refusingRootDirFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	return refusingRootStat(), 0
}
func (d *refusingRootDirFile) Readdir(int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	if d.fs != nil && d.fs.active() {
		d.fs.record("/")
	}
	return nil, experimentalsys.EACCES
}
func (refusingRootDirFile) Close() experimentalsys.Errno { return 0 }
