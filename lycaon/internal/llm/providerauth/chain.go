package providerauth

// Ambient credential chains a provider kind template may name in
// ambient_auth. Each chain has one readiness probe; the provider catalog
// refuses a template that names any other chain.
const (
	ChainAWSSDK    = "aws-sdk-chain"
	ChainGoogleADC = "google-adc"
)

// KnownChain reports whether chain is empty or a chain this package probes.
func KnownChain(chain string) bool {
	switch chain {
	case "", ChainAWSSDK, ChainGoogleADC:
		return true
	}
	return false
}
