package providerauth

// ConfigurationState reports whether a provider entry is configured.
type ConfigurationState string

const (
	ConfigurationValid   ConfigurationState = "valid"
	ConfigurationInvalid ConfigurationState = "invalid"
)

// AuthenticationState reports what is known about a provider's credentials.
type AuthenticationState string

const (
	AuthenticationMissing       AuthenticationState = "missing"
	AuthenticationUnverified    AuthenticationState = "unverified"
	AuthenticationNotApplicable AuthenticationState = "not_applicable"
)

// Ready reports a configured provider whose credentials are present or not
// needed.
func Ready(configuration ConfigurationState, authentication AuthenticationState) bool {
	if configuration != ConfigurationValid {
		return false
	}
	return authentication == AuthenticationUnverified || authentication == AuthenticationNotApplicable
}
