package pythonruntime

import (
	"crypto/sha256"
	"io/fs"
	"math"
	"path"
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
}

// Empty reports whether no outside-path denials were observed.
func (s *OutsidePathSummary) Empty() bool {
	return s == nil || s.Attempts <= 0
}

// Clone returns a deep copy of s, or nil when s is empty.
func (s *OutsidePathSummary) Clone() *OutsidePathSummary {
	if s.Empty() {
		return nil
	}
	var samples []OutsidePathSample
	if len(s.Samples) > 0 {
		samples = make([]OutsidePathSample, len(s.Samples))
		copy(samples, s.Samples)
	}
	return &OutsidePathSummary{
		Attempts:   s.Attempts,
		Samples:    samples,
		HasOmitted: s.HasOmitted,
	}
}

// MergeOutsidePathSummaries combines two summaries in execution order,
// saturating Attempts at MaxOutsidePathAttempts and retaining up to
// MaxOutsidePathSamples distinct samples by PathID in first-seen order.
func MergeOutsidePathSummaries(a, b *OutsidePathSummary) *OutsidePathSummary {
	if a.Empty() && b.Empty() {
		return nil
	}
	if a.Empty() {
		return b.Clone()
	}
	if b.Empty() {
		return a.Clone()
	}
	out := &OutsidePathSummary{
		Attempts:   addSaturatingInt32(a.Attempts, b.Attempts),
		Samples:    make([]OutsidePathSample, 0, min(len(a.Samples)+len(b.Samples), MaxOutsidePathSamples)),
		HasOmitted: a.HasOmitted || b.HasOmitted,
	}
	appendUnique := func(sample OutsidePathSample) {
		for _, existing := range out.Samples {
			if existing.PathID == sample.PathID {
				return
			}
		}
		if len(out.Samples) >= MaxOutsidePathSamples {
			out.HasOmitted = true
			return
		}
		out.Samples = append(out.Samples, sample)
	}
	for _, sample := range a.Samples {
		appendUnique(sample)
	}
	for _, sample := range b.Samples {
		appendUnique(sample)
	}
	return out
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

	mu         sync.Mutex
	attempts   int32
	samples    []OutsidePathSample
	hasOmitted bool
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
	if r.attempts < MaxOutsidePathAttempts {
		r.attempts++
	}
	norm := normalizeOutsideGuestPath(rawPath)
	digest := sha256.Sum256([]byte(norm))
	for _, existing := range r.samples {
		if existing.PathID == digest {
			return
		}
	}
	if len(r.samples) >= MaxOutsidePathSamples {
		r.hasOmitted = true
		return
	}
	if len(norm) > maxRetainedRawOutsidePathBytes {
		r.samples = append(r.samples, OutsidePathSample{
			PathID:   digest,
			Withheld: true,
		})
		return
	}
	r.samples = append(r.samples, OutsidePathSample{
		Path:   norm,
		PathID: digest,
	})
}

// Summary returns a snapshot of recorded denials, or nil if none occurred.
func (r *OutsidePathRecorder) Summary() *OutsidePathSummary {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attempts <= 0 {
		return nil
	}
	samples := make([]OutsidePathSample, len(r.samples))
	copy(samples, r.samples)
	return &OutsidePathSummary{
		Attempts:   r.attempts,
		Samples:    samples,
		HasOmitted: r.hasOmitted,
	}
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
// every filesystem operation is refused with EACCES and recorded once, except
// Stat/Lstat on exact non-root strict ancestor components of active guest
// mounts (still refused with EACCES, without recording).
type refusingRootFS struct {
	experimentalsys.UnimplementedFS
	recorder        *OutsidePathRecorder
	strictAncestors map[string]struct{}
}

func newRefusingRootFS(recorder *OutsidePathRecorder, activeGuestMounts ...string) *refusingRootFS {
	f := &refusingRootFS{recorder: recorder}
	f.setActiveMounts(activeGuestMounts)
	return f
}

func (f *refusingRootFS) setActiveMounts(guestMounts []string) {
	if f == nil || len(guestMounts) == 0 {
		return
	}
	anc := make(map[string]struct{})
	for _, m := range guestMounts {
		trimmed := strings.TrimSpace(m)
		if !strings.HasPrefix(trimmed, "/") {
			continue
		}
		cleanMount := path.Clean(trimmed)
		for p := path.Dir(cleanMount); p != "/" && p != "." && p != ""; p = path.Dir(p) {
			anc[p] = struct{}{}
		}
	}
	if len(anc) > 0 {
		f.strictAncestors = anc
	}
}

func (f *refusingRootFS) isStrictMountAncestorStat(raw string) bool {
	if f == nil || len(f.strictAncestors) == 0 {
		return false
	}
	if raw == "" || raw == "." || raw == "/" {
		return false
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return false
		}
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(raw, "/"))
	if cleaned == "/" {
		return false
	}
	_, ok := f.strictAncestors[cleaned]
	return ok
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
	if !f.isStrictMountAncestorStat(p) {
		f.record(p)
	}
	return sys.Stat_t{}, experimentalsys.ENOENT
}

func (f *refusingRootFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if !f.active() {
		if cleanGuestRelPath(p) == "." {
			return refusingRootStat(), 0
		}
		return sys.Stat_t{}, experimentalsys.ENOENT
	}
	if !f.isStrictMountAncestorStat(p) {
		f.record(p)
	}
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
	f.record(p)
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
