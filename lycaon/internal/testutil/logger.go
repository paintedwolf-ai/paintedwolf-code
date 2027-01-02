package testutil

import (
	"log"
	"log/slog"
	"testing"
)

// SwapLogger makes logger the default until the test ends. Restoring only the
// slog default would leave the log package writing to logger, and with it every
// later line of the test binary.
func SwapLogger(t testing.TB, logger *slog.Logger) {
	t.Helper()
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
}
