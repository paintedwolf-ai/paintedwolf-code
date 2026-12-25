package adaptertest

import (
	"context"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// NoHook is a quiesce or flush hook for a view whose test holds no writers or writable mappings.
func NoHook(context.Context, string) error { return nil }

// BarrierCallbacks has a publisher capture viewID behind the adapter's checkpoint barrier.
func BarrierCallbacks(adp adapter.Adapter, viewID string) checkpoint.BarrierCallbacks {
	return checkpoint.BarrierCallbacks{
		AcquireAdapterBarrier: func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
			receipt, release, err := adp.CheckpointBarrier(ctx, viewID)
			return receipt.Token, release, err
		},
	}
}

// LiveView returns the view held as viewID by a fake *Mounted adapter on
// selector. Real mounted views must be looked up via workspace.LookupBranchPreparedView.
func LiveView(selector *adapter.Selector, viewID string) (*adapter.PreparedView, bool) {
	for _, adp := range []adapter.Adapter{selector.LinuxAdapter, selector.DarwinAdapter} {
		mounted, ok := adp.(*Mounted)
		if !ok {
			continue
		}
		mounted.mu.RLock()
		held, live := mounted.views[viewID]
		mounted.mu.RUnlock()
		if live {
			return held.view, true
		}
	}
	return nil, false
}
