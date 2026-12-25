package main

import (
	"errors"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/shellcontract"
)

func startupFailureCode(err error) string {
	codes := shellcontract.Values.StartupFailureCodes
	code := codes.BuildFailed
	switch {
	case errors.Is(err, hostlock.ErrStoreInstanceLocked):
		code = codes.StoreLocked
	case errors.Is(err, credentialstore.ErrCustodianAbsent):
		code = codes.CredentialVaultCustodianAbsent
	case errors.Is(err, credentialstore.ErrCustodianUnavailable):
		code = codes.CredentialVaultCustodianUnavailable
	case errors.Is(err, credentialstore.ErrLauncherRefused):
		code = codes.CredentialVaultLauncherRefused
	case errors.Is(err, credentialstore.ErrIdentityMissing):
		code = codes.CredentialVaultIdentityMissing
	case errors.Is(err, credentialstore.ErrVaultCorrupt):
		code = codes.CredentialVaultCorrupt
	}
	return code
}
