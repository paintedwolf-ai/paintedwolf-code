//go:build linux

// Package fuselinux implements the Linux unprivileged FUSE3 worker workspace adapter.
//
// It mounts an engine-served FUSE v7.31 filesystem onto a user-owned directory
// under the worker runtime root using fusermount3 without allow_other, root
// elevation, or /etc/fuse.conf edits.
package fuselinux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const (
	// DefaultFusermountBin is the standard unprivileged FUSE3 mount helper binary on Linux.
	DefaultFusermountBin = "/usr/bin/fusermount3"
	// DefaultFuseDevicePath is the Linux kernel FUSE character device path.
	DefaultFuseDevicePath = "/dev/fuse"
	// DefaultSubtype is the FUSE filesystem subtype reported in /proc/self/mountinfo.
	DefaultSubtype = "lycaon_layeredfs"
	// DefaultCachePolicy states the kernel cache contract. Entries and attributes are cached for
	// DefaultCacheTTL and invalidated by notification when the engine sees a change; the TTL bounds
	// a missed notification. Private Git metadata is never cached, because engine Git tools change it
	// outside the kernel. Writes are write-through, and page cache is dropped at open.
	DefaultCachePolicy = "entry_valid=60s,attr_valid=60s,git_metadata_valid=0,writeback_cache=0,fopen_keep_cache=0,notify_inval,readdirplus"
	// DefaultCacheTTL is how long the kernel keeps an entry or attribute without asking again.
	DefaultCacheTTL = 60 * time.Second
	// DefaultMaxReadAhead is the negotiated FUSE max_readahead size (128 KiB).
	DefaultMaxReadAhead = 131072
	// DefaultMaxWrite is the negotiated FUSE max_write payload size (128 KiB).
	DefaultMaxWrite = 131072
	// FUSEProtocolMajor is the pinned Linux FUSE kernel ABI major version.
	FUSEProtocolMajor = 7
	// FUSEProtocolMinor is the pinned Linux FUSE kernel ABI minor version.
	FUSEProtocolMinor = 31
)

// Config configures the Linux FUSE worker workspace adapter.
type Config struct {
	HostOS                string
	FusermountBin         string
	FuseDevicePath        string
	MountTimeout          time.Duration
	MaxConcurrentRequests int
	MaxLockWaiters        int
	ConfinementCheckFn    func(ctx context.Context, probeCfg adapter.ProbeConfig) error
	// ConfinementVerifyFn proves direct backing denial against Probe's real mounted view.
	ConfinementVerifyFn func(ctx context.Context, view *adapter.PreparedView) error
	MountHookForTest    func(viewID, rootID, mountDir string) error
	ClientSyncFn        func(path string) error
	RemoveAllFn         func(path string) error
	OnMutationHook      func(opcode uint32, rel string)
	OnLockWait          func(unique, start, end uint64, waiting bool)
}

// MountFacts records the concrete mount options, kernel mountinfo identity, and negotiated protocol capabilities.
type MountFacts struct {
	ViewID, RootID, MountID, ConnectionID string
	MountPath, FSName, Subtype            string
	FilesystemType, DevMajorMinor         string
	MountOptions, SuperOptions            string
	ProtocolMajor, ProtocolMinor          uint32
	KernelMinor, GrantedFlags             uint32
	MaxReadAhead, MaxWrite                uint32
	CachePolicy                           string
	ParentDev, MountedDev                 uint64
	OwnerUID, OwnerGID                    uint32
}

type rootMount struct {
	grant        adapter.RootGrant
	mountPath    string
	server       *Server
	facts        MountFacts
	serverDead   atomic.Bool
	unmounted    atomic.Bool
	serverClosed atomic.Bool
}

type viewState struct {
	view            *adapter.PreparedView
	core            *layeredfs.Core
	primaryRoot     string
	mounts          map[string]*rootMount
	denySourcePaths []string
	quiesceHook     func(ctx context.Context, viewID string) error
	flushHook       func(ctx context.Context, viewID string) error
	privateGitMgr   *privategit.Manager
	dirtyMu         sync.Mutex
	dirtyPaths      map[string]map[string]struct{}
	lastFilesSynced int
	lastDirsSynced  int
	accessCount     atomic.Int64
	releasing       atomic.Bool
	coreReleased    atomic.Bool
	runtimeCleaned  atomic.Bool
}

var _ adapter.Adapter = (*Adapter)(nil)

// Adapter implements adapter.Adapter for Linux engine-served FUSE3 worker mounts.
type Adapter struct {
	cfg   Config
	facts adapter.AdapterFacts
	mu    sync.RWMutex
	views map[string]*viewState
}

// New constructs a Linux FUSE worker workspace adapter.
func New(cfg Config) *Adapter {
	if cfg.HostOS == "" {
		cfg.HostOS = runtime.GOOS
	}
	if cfg.FusermountBin == "" {
		if resolved, err := execpkg.LookPath("fusermount3"); err == nil && resolved != "" {
			cfg.FusermountBin = resolved
		} else {
			cfg.FusermountBin = DefaultFusermountBin
		}
	}
	if cfg.FuseDevicePath == "" {
		cfg.FuseDevicePath = DefaultFuseDevicePath
	}
	if cfg.MountTimeout <= 0 {
		cfg.MountTimeout = 10 * time.Second
	}
	return &Adapter{
		cfg: cfg,
		facts: adapter.AdapterFacts{
			AdapterID:                 adapter.AdapterFUSELinux,
			PreparationKind:           adapter.PreparationMounted,
			UntouchedSourceVisibility: adapter.VisibilityLive,
			CacheRevalidation: adapter.CacheRevalidation{
				Mode:                 DefaultCachePolicy,
				ExplicitInvalidation: true,
				AttributeTTL:         DefaultCacheTTL,
			},
			MetadataCapabilities: adapter.MetadataCapabilities{
				SupportsSymlinks: true, SupportsHardLinks: true, SupportsXattrs: true,
				SupportsChmod: true, SupportsTimestamps: true, SupportsPOSIXLocks: true, SupportsFlock: true,
				SupportsFIFOOpen: true,
			},
			SupportsPrivateGit:        true,
			SupportsCheckpointBarrier: true,
			BarrierHoldBound:          layeredfs.DefaultBarrierHoldBound,
			// The mount omits allow_other, so the kernel refuses every other user before the engine sees them.
			OtherUserAccess: adapter.OtherUserAccessNone,
		},
		views: make(map[string]*viewState),
	}
}

// NoopQuiesceHook is a QuiesceHook for callers that have already stopped worker writers on the host.
func NoopQuiesceHook(_ context.Context, _ string) error { return nil }

// NoWritableMappingsFlushHook is a FlushClientHook for callers that hold no writable client mmap regions.
func NoWritableMappingsFlushHook(_ context.Context, _ string) error { return nil }

// ID returns the canonical adapter identifier (adapter.AdapterFUSELinux).
func (a *Adapter) ID() adapter.AdapterID { return adapter.AdapterFUSELinux }

// Name returns the canonical adapter identifier (adapter.AdapterFUSELinux).
func (a *Adapter) Name() adapter.AdapterID { return adapter.AdapterFUSELinux }

// Facts returns the static capability and coherence facts for fuselinux.
func (a *Adapter) Facts() adapter.AdapterFacts { return a.facts }

// MountFactsForView returns the recorded MountFacts for the primary root of viewID.
func (a *Adapter) MountFactsForView(viewID string) (MountFacts, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.views[viewID]; ok {
		if m := st.mounts[st.primaryRoot]; m != nil {
			return m.facts, true
		}
	}
	return MountFacts{}, false
}

// ServerForView returns the primary *Server for viewID, or nil if unknown.
func (a *Adapter) ServerForView(viewID string) *Server {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.views[viewID]; ok {
		if m := st.mounts[st.primaryRoot]; m != nil {
			return m.server
		}
	}
	return nil
}

// CoreForView returns the *layeredfs.Core for viewID, or nil if unknown.
func (a *Adapter) CoreForView(viewID string) *layeredfs.Core {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.views[viewID]; ok {
		return st.core
	}
	return nil
}

// Probe verifies Linux platform support, confinement availability, /dev/fuse access,
// fusermount3 availability, unprivileged FUSE mount/read/write/shell coherence, and cleanup.
func (a *Adapter) Probe(ctx context.Context, probeCfg adapter.ProbeConfig) (adapter.ProbeResult, error) {
	res := adapter.ProbeResult{AdapterID: adapter.AdapterFUSELinux, Attempts: 1}
	if err := ctx.Err(); err != nil {
		res.ReasonCode, res.Diagnostic = adapter.ReasonContextCanceled, err.Error()
		return res, err
	}
	if err := a.preflightProbeChecks(ctx, probeCfg, &res); err != nil {
		return res, err
	}

	probeBase, cleanupBase, err := prepareProbeBaseDir(probeCfg.RuntimeDir)
	if err != nil {
		res.ReasonCode, res.Diagnostic = adapter.ReasonFUSEMountDenied, err.Error()
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}
	defer cleanupBase()

	trunkDir, backingDir, runtimeDir := filepath.Join(probeBase, "trunk"), filepath.Join(probeBase, "backing"), filepath.Join(probeBase, "runtime")
	for _, d := range []string{trunkDir, backingDir, runtimeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			res.ReasonCode, res.Diagnostic = adapter.ReasonFUSEMountDenied, err.Error()
			return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
		}
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "probe.txt"), []byte("seed\n"), 0o644); err != nil {
		res.ReasonCode, res.Diagnostic = adapter.ReasonFUSEMountDenied, err.Error()
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}

	probeViewID := fmt.Sprintf("probe-fuselinux-%d", time.Now().UnixNano())
	prep, pErr := a.Prepare(ctx, adapter.PrepareRequest{
		ViewID: probeViewID, BackingDir: backingDir, RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{{RootID: projectroot.SingleRootID, Label: projectroot.SingleRootID, SourcePath: trunkDir, IsPrimary: true}},
	})
	if pErr != nil {
		res.ReasonCode, res.Diagnostic = classifyProbeError(pErr), pErr.Error()
		return res, pErr
	}
	res.MountExercised = true
	defer func() { _, _ = a.Release(context.WithoutCancel(ctx), probeViewID) }()

	readOut, readExit, rErr := execpkg.Run(ctx, "/bin/sh", []string{"-c", "cat probe.txt"}, execpkg.ExecOpts{Launch: execpkg.HostLaunch("fuse_probe"), Dir: prep.PrimaryWorkPath})
	if rErr != nil || readExit != 0 || string(readOut) != "seed\n" {
		res.ReasonCode, res.Diagnostic = adapter.ReasonProbeReadWriteFailed, fmt.Sprintf("probe read failed: exit=%d err=%v out=%q", readExit, rErr, string(readOut))
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: rErr}
	}
	res.ReadExercised = true

	out, exitCode, cErr := execpkg.Run(ctx, "/bin/sh", []string{"-c", "printf 'coherent-probe\\n' > probe.txt && cat probe.txt"}, execpkg.ExecOpts{Launch: execpkg.HostLaunch("fuse_probe"), Dir: prep.PrimaryWorkPath})
	if cErr != nil || exitCode != 0 || strings.TrimSpace(string(out)) != "coherent-probe" {
		res.ReasonCode, res.Diagnostic = adapter.ReasonProbeReadWriteFailed, fmt.Sprintf("shell coherence check failed: exit=%d err=%v out=%q", exitCode, cErr, string(out))
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: cErr}
	}
	res.WriteExercised = true

	trunkRaw, tErr := os.ReadFile(filepath.Join(trunkDir, "probe.txt"))
	if tErr != nil {
		res.ReasonCode, res.Diagnostic = adapter.ReasonProbeReadWriteFailed, tErr.Error()
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: tErr}
	}
	if string(trunkRaw) != "seed\n" {
		res.ReasonCode, res.Diagnostic = adapter.ReasonBackingConfinementFailed, "trunk file mutated during probe"
		return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: adapter.ErrRefused}
	}
	if a.cfg.ConfinementVerifyFn != nil {
		if vErr := a.cfg.ConfinementVerifyFn(ctx, prep); vErr != nil {
			res.ReasonCode, res.Diagnostic, res.BackingDenialVerified = adapter.ConfinementFailureReason(vErr), vErr.Error(), false
			return res, &adapter.AdapterError{AdapterID: adapter.AdapterFUSELinux, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: vErr}
		}
	}

	if _, rErr := a.Release(ctx, probeViewID); rErr != nil {
		res.ReasonCode, res.Diagnostic = adapter.ReasonCleanupFailed, rErr.Error()
		return res, rErr
	}
	res.CleanedUp, res.Supported = true, true
	return res, nil
}
