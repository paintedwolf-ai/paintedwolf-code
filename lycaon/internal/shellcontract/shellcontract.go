// Package shellcontract holds the values the engine and the desktop shell must
// agree on. The shell reads the same contract.json.
package shellcontract

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed contract.json
var contractJSON []byte

// StartupFailureCodes holds the closed set of structured startup failure codes
// emitted by the engine and observed by the desktop shell.
type StartupFailureCodes struct {
	StoreLocked                         string `json:"store_locked"`
	CredentialVaultCustodianAbsent      string `json:"credential_vault_custodian_absent"`
	CredentialVaultCustodianUnavailable string `json:"credential_vault_custodian_unavailable"`
	CredentialVaultLauncherRefused      string `json:"credential_vault_launcher_refused"`
	CredentialVaultIdentityMissing      string `json:"credential_vault_identity_missing"`
	CredentialVaultCorrupt              string `json:"credential_vault_corrupt"`
	BuildFailed                         string `json:"build_failed"`
}

// All returns every declared engine startup failure code in contract order.
func (c StartupFailureCodes) All() []string {
	return []string{
		c.StoreLocked,
		c.CredentialVaultCustodianAbsent,
		c.CredentialVaultCustodianUnavailable,
		c.CredentialVaultLauncherRefused,
		c.CredentialVaultIdentityMissing,
		c.CredentialVaultCorrupt,
		c.BuildFailed,
	}
}

// Contract is the engine–shell agreement.
type Contract struct {
	// StoreInstanceLockedExit is `serve`'s exit status when the store lock is
	// held; retrying cannot help.
	StoreInstanceLockedExit int `json:"store_instance_locked_exit"`
	// ShutdownBudgetSeconds is the engine's worst-case ordered shutdown; the
	// shell's graceful-stop wait must exceed it.
	ShutdownBudgetSeconds int `json:"shutdown_budget_seconds"`
	// APITokenMaxBytes bounds the length-prefixed API bearer token exchanged on
	// stdin between desktop shell and engine.
	APITokenMaxBytes int `json:"api_token_max_bytes"`
	// StartupFailureCodes are the closed structured failure codes emitted on
	// the startup protocol.
	StartupFailureCodes StartupFailureCodes `json:"startup_failure_codes"`
}

// Values is the embedded contract.
var Values = func() Contract {
	var value Contract
	if err := json.Unmarshal(contractJSON, &value); err != nil {
		panic(err)
	}
	if value.APITokenMaxBytes <= 0 {
		panic(fmt.Sprintf("shellcontract: invalid api_token_max_bytes %d", value.APITokenMaxBytes))
	}
	seen := make(map[string]struct{}, 7)
	for _, code := range value.StartupFailureCodes.All() {
		if code == "" || strings.TrimSpace(code) != code {
			panic(fmt.Sprintf("shellcontract: invalid startup failure code %q", code))
		}
		if _, dup := seen[code]; dup {
			panic(fmt.Sprintf("shellcontract: duplicate startup failure code %q", code))
		}
		seen[code] = struct{}{}
	}
	return value
}()
