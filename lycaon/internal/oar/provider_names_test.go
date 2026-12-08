package oar

import "testing"

// Providers are keyed by published fact name, the key Ensure looks up; a
// host fact's bare name is refused rather than registered where no rule
// reaches it.
func TestRegisterProviderAcceptsOnlyPublishedFactNames(t *testing.T) {
	noop := func(*GuardContext) error { return nil }
	for _, d := range factDecls {
		published := publishedName(d.name, d.tier)
		NewGuardContext().RegisterProvider(published, noop)
		(&GuardPipeline{}).SetFactProvider(published, noop)
		if d.tier != FactTierHost {
			continue
		}
		for _, register := range []func(){
			func() { NewGuardContext().RegisterProvider(d.name, noop) },
			func() { (&GuardPipeline{}).SetFactProvider(d.name, noop) },
		} {
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("provider registered under bare host fact name %q", d.name)
					}
				}()
				register()
			}()
		}
	}
}
