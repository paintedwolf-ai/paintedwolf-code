package security

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
)

// LoadFloors loads key-material and credential-store paths and checks the
// catalog of refusals the sandbox does not report.
func (b *Detections) LoadFloors() error {
	if err := b.installKeyMaterial(); err != nil {
		return err
	}
	if err := b.installCredentialStores(); err != nil {
		return err
	}
	return confine.CheckHarmlessRefusals()
}

// installKeyMaterial installs the key-material floor and its OS credential
// stores as one source.
func (b *Detections) installKeyMaterial() error {
	paths, err := detectionpack.BundledKeyMaterialPaths()
	if err != nil {
		return fmt.Errorf("key material catalogue: %w", err)
	}
	stores, err := detectionpack.BundledOSCredentialStores()
	if err != nil {
		return fmt.Errorf("key material catalogue: %w", err)
	}
	floor := confine.KeyMaterial{Paths: paths, OSStores: confine.OSCredentialStores{Paths: stores.Paths, Readable: stores.Readable}}
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return floor })
	return nil
}

func (b *Detections) installCredentialStores() error {
	bundled, err := detectionpack.BundledCredentialStorePaths()
	if err != nil {
		return fmt.Errorf("credential store catalogue: %w", err)
	}
	confine.SetCredentialStorePathsSource(func() []string {
		// Preserve bundled deny paths when overlays add paths or fail to load.
		current := b.current.Load()
		if current == nil {
			return bundled
		}
		merged := append([]string(nil), bundled...)
		return append(merged, current.matcher.CredentialStorePaths()...)
	})
	return nil
}
