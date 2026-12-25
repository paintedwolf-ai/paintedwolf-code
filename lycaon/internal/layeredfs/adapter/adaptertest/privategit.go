package adaptertest

import (
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// bindGit binds each root's Git as a mounting adapter does, with a fixture identity for the mount.
func (a *Mounted) bindGit(req adapter.PrepareRequest, view *adapter.PreparedView) error {
	mgr, _ := req.GitInterceptor.(*privategit.Manager)
	if mgr == nil {
		return nil
	}
	return adapter.BindMountedGit(mgr, req, view, func(string) privategit.MountedViewBinding {
		return privategit.MountedViewBinding{
			Mounted: true, MountID: "fixture:" + req.ViewID, Active: true,
			IsActive: func() bool { return a.IsViewActive(req.ViewID) },
		}
	})
}
