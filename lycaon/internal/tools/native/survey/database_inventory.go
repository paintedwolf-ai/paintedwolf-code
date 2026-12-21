package survey

import (
	"context"
	"errors"
	"maps"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// platformWatchBarrierOrdered reports whether SettleRootStatus proves FIFO
// delivery of prior local filesystem mutations on this platform. Only Linux
// inotify provides an ordered sentinel barrier; Darwin FSEvents can deliver
// sentinel events ahead of earlier creates, unlinks, or renames.
func platformWatchBarrierOrdered() bool {
	return runtime.GOOS == "linux"
}

func (v *DatabaseView) settleCatalog(ctx context.Context) bool {
	v.settled = true
	if !repochange.Coverage(v.Root.Path).Complete {
		return false
	}
	settle := v.settleWatch
	if settle == nil {
		if !platformWatchBarrierOrdered() {
			return false
		}
		settle = repochange.SettleRootStatus
	}
	status := settle(ctx, v.Root.Path, safecmd.SurveyCatalogJoin)
	if ctx.Err() != nil {
		return false
	}
	return status == repochange.SettleQuiet && repochange.Coverage(v.Root.Path).Complete
}

// Only a settled, fresh watched generation on an ordered barrier can prove
// membership. The same visitor prunes both the live walk and the pinned
// catalog before materialization.
func (v *DatabaseView) walkSources(ctx context.Context, visit func(sourcecatalog.Entry) sourcecatalog.WalkStep) error {
	if err := v.ignored.Err(); err != nil {
		return err
	}
	catalog := v.Catalog
	if catalog == nil {
		catalog = sourcecatalog.Process()
	}
	root := sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path}
	useCatalog := v.catalogProven
	if useCatalog && !v.settled {
		useCatalog = v.settleCatalog(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if useCatalog {
		snap, fresh, err := catalog.ObserveWithin(ctx, v.Tools.Identity.ProjectID, []sourcecatalog.Root{root}, safecmd.SurveyCatalogJoin)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		snapEpoch, hasEpoch := snap.Epochs[root.ID]
		if err == nil && fresh && snap.State == sourcecatalog.StateReady &&
			!snap.Moving && !snap.RootBoundary && !snap.Refreshing &&
			repochange.Coverage(root.Path).Complete &&
			hasEpoch && repochange.EpochCurrent(root.Path, snapEpoch) {
			var expansionErr error
			err = snap.Walk(ctx, root.ID, ".", func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
				step := visit(e)
				if step != sourcecatalog.WalkContinue || !e.IsDir || e.IsSymlink || (!e.Boundary && catalog.BoundaryPath(ctx, root.Path, e.Path, true) == "") {
					return step
				}
				subtree := sourcecatalog.Root{ID: root.ID + "\x00" + e.Path, Path: filepath.Join(root.Path, filepath.FromSlash(e.Path)), Within: root.Path}
				sub, openErr := catalog.ObserveDependencyScope(ctx, subtree)
				if openErr != nil || sub.State != sourcecatalog.StateReady || sub.RootBoundary || sub.Moving {
					expansionErr = graph.ErrInventoryPartial
					return sourcecatalog.WalkStop
				}
				stopped, partial := false, false
				expansionErr = sub.Walk(ctx, subtree.ID, ".", func(child sourcecatalog.Entry) sourcecatalog.WalkStep {
					child.Path = path.Join(e.Path, child.Path)
					action := visit(child)
					stopped = action == sourcecatalog.WalkStop
					partial = partial || child.Boundary && action == sourcecatalog.WalkContinue
					return action
				})
				if partial {
					expansionErr = graph.ErrInventoryPartial
				}
				if expansionErr != nil || stopped {
					return sourcecatalog.WalkStop
				}
				return sourcecatalog.WalkSkip
			})
			if expansionErr != nil {
				return expansionErr
			}
			return err
		}
	}
	return sandbox.SurveyWalk(ctx, root.Path, sandbox.SurveyOptions{IncludeHidden: true}, func(item sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		info, err := item.DirEntry.Info()
		if err != nil {
			return sandbox.SurveyStop, err
		}
		step := visit(sourcecatalog.Entry{Depth: item.Depth, Name: item.DirEntry.Name(), Path: item.Rel, IsDir: item.IsDir, IsSymlink: item.IsSymlink, Mode: uint32(info.Mode()), Size: info.Size()})
		switch step {
		case sourcecatalog.WalkStop:
			return sandbox.SurveyStop, nil
		case sourcecatalog.WalkSkip:
			return sandbox.SurveySkipDir, nil
		default:
			return sandbox.SurveyContinue, nil
		}
	})
}

func (v *DatabaseView) prepareContinuation(ctx context.Context) error {
	if v.catalogProven {
		if !v.settleCatalog(ctx) {
			if err := ctx.Err(); err != nil {
				return err
			}
			v.catalogProven = false
		}
		if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
			return graph.ErrRevoked
		}
		if v.catalogProven {
			return nil
		}
	}
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		return graph.ErrRevoked
	}
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil || currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	return ctx.Err()
}

// verifyContinuation proves that every prior positive disk pin and negative
// path lookup on this view still matches the live filesystem when watch
// delivery is unproven or degraded, preventing silent cross-generation mixing.
func (v *DatabaseView) verifyContinuation(ctx context.Context) error {
	if !repochange.EpochCurrent(v.Root.Path, v.epoch) {
		return graph.ErrRevoked
	}
	currentDrafts, currentBlocked, err := v.drafts(ctx)
	if err != nil || currentBlocked != v.blockedAtPin || !maps.Equal(currentDrafts, v.draftsAtPin) {
		return graph.ErrRevoked
	}
	for name, prev := range v.files {
		if _, isDraft := v.draftsAtPin[name]; isDraft {
			continue
		}
		fresh, err := v.capture(ctx, name, tools.EditorDocumentState{})
		if err != nil {
			return graph.ErrRevoked
		}
		fresh.close()
		if fresh.file != prev.file {
			return graph.ErrRevoked
		}
	}
	rootFD := -1
	defer func() {
		if rootFD >= 0 {
			_ = unix.Close(rootFD)
		}
	}()
	for name, narrowErr := range v.narrow {
		if narrowErr != nil {
			continue
		}
		if _, pinned := v.files[name]; pinned || !v.acceptsSource(name) {
			continue
		}
		if rootFD < 0 {
			fd, err := v.openVerifiedRoot()
			if err != nil {
				return err
			}
			rootFD = fd
		}
		if err := v.verifyNegativePath(rootFD, name); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// verifyNegativePath walks a prior negative path relative to the held root
// directory descriptor using O_NOFOLLOW at every intermediate directory and
// AT_SYMLINK_NOFOLLOW at the leaf. Holding each opened directory descriptor
// prevents ancestor replacement from escaping the root or probing outside
// symlink targets while preserving revocation on genuine visible creation.
func (v *DatabaseView) verifyNegativePath(rootFD int, name string) error {
	parts := strings.Split(name, "/")
	dirFD := rootFD
	defer func() {
		if dirFD != rootFD {
			_ = unix.Close(dirFD)
		}
	}()
	for i, part := range parts {
		if v.beforeNegativeStep != nil {
			v.beforeNegativeStep(i, part)
		}
		if i < len(parts)-1 {
			nextFD, err := openatNoFollowDir(dirFD, part)
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil
			}
			if err != nil {
				return graph.ErrRevoked
			}
			if dirFD != rootFD {
				_ = unix.Close(dirFD)
			}
			dirFD = nextFD
			continue
		}
		st, err := fstatatNoFollow(dirFD, part)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		if err != nil {
			return graph.ErrRevoked
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			return graph.ErrRevoked
		}
	}
	return nil
}

// pinRootIdentity captures the authorized root directory's (dev, ino) identity
// at admission without retaining an idle descriptor across statements.
func (v *DatabaseView) pinRootIdentity() error {
	fd, err := openConfinedRoot(v.Root.Path)
	if err != nil {
		return graph.ErrRevoked
	}
	st, statErr := fstatFD(fd)
	_ = unix.Close(fd)
	if statErr != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return graph.ErrRevoked
	}
	v.rootDev = uint64(st.Dev)
	v.rootIno = uint64(st.Ino)
	v.rootPinned = true
	return nil
}

// openVerifiedRoot opens v.Root.Path and proves its directory object matches
// the (dev, ino) identity pinned at admission, failing closed before any child
// lookup if the root was replaced or cannot be verified.
func (v *DatabaseView) openVerifiedRoot() (int, error) {
	if v.beforeRootAcquire != nil {
		v.beforeRootAcquire()
	}
	if !v.rootPinned {
		return -1, graph.ErrRevoked
	}
	fd, err := openConfinedRoot(v.Root.Path)
	if err != nil {
		return -1, graph.ErrRevoked
	}
	st, statErr := fstatFD(fd)
	if statErr != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || uint64(st.Dev) != v.rootDev || uint64(st.Ino) != v.rootIno {
		_ = unix.Close(fd)
		return -1, graph.ErrRevoked
	}
	return fd, nil
}

func openConfinedRoot(rootPath string) (int, error) {
	for {
		fd, err := unix.Open(rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func fstatFD(fd int) (unix.Stat_t, error) {
	var st unix.Stat_t
	for {
		err := unix.Fstat(fd, &st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return st, err
	}
}

func openatNoFollowDir(dirFD int, part string) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func fstatatNoFollow(dirFD int, part string) (unix.Stat_t, error) {
	var st unix.Stat_t
	for {
		err := unix.Fstatat(dirFD, part, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return st, err
	}
}
