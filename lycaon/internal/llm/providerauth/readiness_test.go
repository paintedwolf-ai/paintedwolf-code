package providerauth

import "testing"

func TestReadyRequiresValidConfigurationAndUsableCredentials(t *testing.T) {
	for _, configuration := range []ConfigurationState{ConfigurationValid, ConfigurationInvalid, "undeclared"} {
		for _, authentication := range []AuthenticationState{AuthenticationMissing, AuthenticationUnverified, AuthenticationNotApplicable, "undeclared"} {
			want := configuration == ConfigurationValid && (authentication == AuthenticationUnverified || authentication == AuthenticationNotApplicable)
			if got := Ready(configuration, authentication); got != want {
				t.Errorf("Ready(%q, %q) = %v, want %v", configuration, authentication, got, want)
			}
		}
	}
}
