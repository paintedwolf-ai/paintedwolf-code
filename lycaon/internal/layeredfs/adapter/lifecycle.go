package adapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// RetainedGitObjectsDirOfView is the object store the repositories of a materialized view borrow
// from, shared by every view prepared under the same runtime directory.
func RetainedGitObjectsDirOfView(runtimeViewDir string) string {
	return RetainedGitObjectsDir(filepath.Dir(filepath.Dir(runtimeViewDir)))
}

// RetainedGitObjectsDir is the object store shared by the materialized views prepared under runtimeDir.
func RetainedGitObjectsDir(runtimeDir string) string {
	return filepath.Join(retainedGitStoreDir(runtimeDir), "objects")
}

func retainedGitStoreDir(runtimeDir string) string {
	return filepath.Join(runtimeDir, "retained-git-store")
}

func initViewDirs(viewID, runtimeDir, backingDir string) (string, string, error) {
	if viewID == "" {
		return "", "", fmt.Errorf("ViewID is required")
	}
	if runtimeDir == "" {
		return "", "", fmt.Errorf("RuntimeDir is required")
	}
	viewDir := filepath.Join(runtimeDir, "views", viewID)
	if err := os.MkdirAll(viewDir, 0o700); err != nil {
		return "", "", err
	}
	if backingDir == "" {
		backingDir = filepath.Join(viewDir, "backing")
	}
	if err := os.MkdirAll(backingDir, 0o700); err != nil {
		return "", "", err
	}
	return viewDir, backingDir, nil
}

func exerciseProbeReadWrite(srcDir, backingDir string, res *ProbeResult) error {
	seedFile := filepath.Join(srcDir, "probe.txt")
	if err := os.WriteFile(seedFile, []byte("probe-seed"), 0o600); err != nil {
		res.ReasonCode = ReasonProbeReadWriteFailed
		res.Diagnostic = err.Error()
		return err
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "probe-view",
		BackingDir: backingDir,
		Roots:      []layeredfs.RootSpec{{ID: "probe", TrunkPath: srcDir, IsPrimary: true}},
	})
	if err != nil {
		res.ReasonCode = ReasonProbeReadWriteFailed
		res.Diagnostic = err.Error()
		return err
	}
	defer func() { _ = core.ReleaseView() }()

	qp := layeredfs.QualifiedPath{RootID: "probe", Rel: "probe.txt"}
	got, err := core.ReadFile(qp)
	if err != nil || !bytes.Equal(got, []byte("probe-seed")) {
		res.ReasonCode = ReasonProbeReadWriteFailed
		res.Diagnostic = "probe read mismatch"
		return fmt.Errorf("probe read mismatch: %w", err)
	}
	res.ReadExercised = true

	if _, err := core.WriteFile(qp, []byte("probe-mutated"), 0o600); err != nil {
		res.ReasonCode = ReasonProbeReadWriteFailed
		res.Diagnostic = err.Error()
		return err
	}
	res.WriteExercised = true
	return nil
}

// holdCopiedView captures the view's folder and then holds its Core.
func holdCopiedView(ctx context.Context, core *layeredfs.Core, capture func(context.Context) error) (layeredfs.BarrierToken, func() error, error) {
	fail := func(step string, err error) (layeredfs.BarrierToken, func() error, error) {
		return layeredfs.BarrierToken{}, nil, &AdapterError{
			AdapterID: AdapterEagerCopy, Op: "checkpoint_barrier", ReasonCode: ReasonBarrierFailed,
			Diagnostic: fmt.Sprintf("%s failed: %v", step, err), Cause: err,
		}
	}
	if err := capture(ctx); err != nil {
		return fail("capture the folder", err)
	}
	token, err := core.BeginCheckpointBarrier(ctx)
	if err != nil {
		return fail("begin core barrier", err)
	}
	var releaseOnce sync.Once
	var releaseErr error
	releaseFn := func() error {
		releaseOnce.Do(func() {
			releaseErr = core.EndCheckpointBarrier(token)
			if errors.Is(releaseErr, layeredfs.ErrBarrierExpired) {
				releaseErr = &AdapterError{
					AdapterID: AdapterEagerCopy, Op: "checkpoint_barrier", ReasonCode: ReasonBarrierExpired,
					Diagnostic: fmt.Sprintf("the barrier held writes past %s and released them", core.BarrierHoldBound()), Cause: releaseErr,
				}
			}
		})
		return releaseErr
	}
	return token, releaseFn, nil
}
