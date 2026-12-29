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

func executeCheckpointBarrier(
	ctx context.Context,
	adapterID AdapterID,
	core *layeredfs.Core,
	quiesceHook func(ctx context.Context, viewID string) error,
	flushHook func(ctx context.Context, viewID string) error,
) (BarrierReceipt, func() error, error) {
	viewID := core.ViewID()
	if quiesceHook != nil {
		if err := quiesceHook(ctx, viewID); err != nil {
			return BarrierReceipt{}, nil, &AdapterError{
				AdapterID:  adapterID,
				Op:         "checkpoint_barrier",
				ReasonCode: ReasonBarrierFailed,
				Diagnostic: fmt.Sprintf("quiesce writers failed: %v", err),
				Cause:      err,
			}
		}
	}
	token, err := core.BeginCheckpointBarrier(ctx)
	if err != nil {
		return BarrierReceipt{}, nil, &AdapterError{
			AdapterID:  adapterID,
			Op:         "checkpoint_barrier",
			ReasonCode: ReasonBarrierFailed,
			Diagnostic: fmt.Sprintf("begin core barrier failed: %v", err),
			Cause:      err,
		}
	}
	var releaseOnce sync.Once
	var releaseErr error
	releaseFn := func() error {
		releaseOnce.Do(func() {
			releaseErr = core.EndCheckpointBarrier(token)
			if errors.Is(releaseErr, layeredfs.ErrBarrierExpired) {
				releaseErr = &AdapterError{
					AdapterID: adapterID, Op: "checkpoint_barrier", ReasonCode: ReasonBarrierExpired,
					Diagnostic: fmt.Sprintf("the barrier held writes past %s and released them", core.BarrierHoldBound()), Cause: releaseErr,
				}
			}
		})
		return releaseErr
	}
	if flushHook != nil {
		if fErr := flushHook(ctx, viewID); fErr != nil {
			_ = releaseFn()
			return BarrierReceipt{}, nil, &AdapterError{
				AdapterID:  adapterID,
				Op:         "checkpoint_barrier",
				ReasonCode: ReasonBarrierFailed,
				Diagnostic: fmt.Sprintf("flush client dirty data failed: %v", fErr),
				Cause:      fErr,
			}
		}
	}
	return BarrierReceipt{
		ViewID:                  viewID,
		AdapterID:               adapterID,
		Token:                   token,
		WritersQuiesced:         true,
		OperationsDrained:       true,
		DirtyDataFlushed:        true,
		WritableMappingsFlushed: true,
	}, releaseFn, nil
}
