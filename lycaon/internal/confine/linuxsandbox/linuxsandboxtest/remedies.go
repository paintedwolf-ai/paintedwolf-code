// Package linuxsandboxtest lists the sandbox vocabulary for contract tests.
package linuxsandboxtest

import "github.com/lycaon/lycaon/internal/confine/linuxsandbox"

// Remedies lists every remedy a confinement refusal can name.
func Remedies() []linuxsandbox.Remedy {
	return []linuxsandbox.Remedy{
		linuxsandbox.RemedyInstallPackage, linuxsandbox.RemedyLoadEngineProfile,
		linuxsandbox.RemedyEnableUserNamespaces, linuxsandbox.RemedyReviewNamespaceLimits,
		linuxsandbox.RemedyReviewHostPolicy, linuxsandbox.RemedyUpgradeKernel,
		linuxsandbox.RemedyAllowSupervision,
	}
}
