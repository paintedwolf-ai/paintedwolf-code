package security

import (
	"fmt"

	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// Capture redaction can run before the capability store has reconciled.
func (b *Runtime) Capabilities() *secretcap.Service { return b.capabilities.Load() }

func (b *Runtime) BuildCapabilities(registry *tools.DefaultRegistry, authority interface{ SetSecretResolver(*secretcap.Service) }) error {
	if b.Capabilities() != nil {
		return nil
	}
	remember := func(rootSessionID string, values []secretmatch.Remembered) {
		if b.Harvest != nil {
			b.Harvest.Remember(rootSessionID, values...)
		}
	}
	service, err := secretcap.New(b.database, remember)
	if err != nil {
		return fmt.Errorf("secret capability store: %w", err)
	}
	service.Reveals.SetPresence(b.Presence)
	service.SetUnlocks(b.Unlocks)
	service.SetFingerprinter(b.Fingerprinter)
	service.SetBaseEnvChecker(lycexec.IsBaseLaunchEnvironmentKey)
	// Unlocks live in memory, so none survived the last engine.
	if err := service.Reveals.CloseUnlocksLeftOpen(b.ctx); err != nil {
		return err
	}
	if err := service.Reconcile(b.ctx); err != nil {
		return fmt.Errorf("reconcile secret capabilities: %w", err)
	}
	if err := native.RegisterSecretCapabilityTools(registry, service); err != nil {
		return fmt.Errorf("secret capability tools: %w", err)
	}
	b.capabilities.Store(service)
	authority.SetSecretResolver(service)
	return nil
}
