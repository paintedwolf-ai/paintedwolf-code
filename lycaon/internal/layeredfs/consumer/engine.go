package consumer

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// EngineConfig configures a consumer Engine for a worker view.
type EngineConfig struct {
	Core            *layeredfs.Core
	CheckpointStore *checkpoint.Store
	// ViewPaths are the mounted paths the view answers for.
	ViewPaths []string
	MultiRoot bool
}

// Engine reports the changes of one mounted worker view and of its checkpoints.
type Engine struct {
	core      *layeredfs.Core
	ckptStore *checkpoint.Store
	viewPaths []string
	multiRoot bool
}

// NewEngine constructs an Engine and registers it for its view's paths.
func NewEngine(cfg EngineConfig) *Engine {
	eng := &Engine{core: cfg.Core, ckptStore: cfg.CheckpointStore, viewPaths: cfg.ViewPaths, multiRoot: cfg.MultiRoot}
	eng.registerViewPaths()
	return eng
}

func (e *Engine) registerViewPaths() {
	for _, viewPath := range e.viewPaths {
		RegisterBranchEngine(viewPath, e)
	}
}

// IsInternalStoragePath reports whether rel is an internal storage or VCS metadata path.
func IsInternalStoragePath(rel string) bool {
	cleaned := path.Clean(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "/"))
	for seg := range strings.SplitSeq(cleaned, "/") {
		switch seg {
		case ".git", ".lycaon-work", settingsoverlay.DirName(), ".provision.lock":
			return true
		}
	}
	return false
}
