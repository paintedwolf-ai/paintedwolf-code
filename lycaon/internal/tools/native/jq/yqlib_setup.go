package jq

import (
	"log/slog"
	"sync"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

var yqlibSetup sync.Once

// SetupYqlib writes the settings yqlib keeps for the whole process, once and
// before their first reader. Everything else a run needs belongs to that run,
// so any number of them can use the library at the same time.
func SetupYqlib() {
	yqlibSetup.Do(func() {
		yqlib.GetLogger().SetLevel(slog.LevelError)
		yqlib.InitExpressionParser()
		// Environment, file and system operators would reach the host process.
		yqlib.ConfiguredSecurityPreferences = yqlib.SecurityPreferences{DisableEnvOps: true, DisableFileOps: true}
	})
}
