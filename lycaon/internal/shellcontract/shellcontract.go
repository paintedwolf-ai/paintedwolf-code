// Package shellcontract holds the values the engine and the desktop shell must
// agree on. The shell reads the same contract.json.
package shellcontract

import (
	_ "embed"
	"encoding/json"
)

//go:embed contract.json
var contractJSON []byte

// Contract is the engine–shell agreement.
type Contract struct {
	// StoreInstanceLockedExit is `serve`'s exit status when the store lock is
	// held; retrying cannot help.
	StoreInstanceLockedExit int `json:"store_instance_locked_exit"`
	// ShutdownBudgetSeconds is the engine's worst-case ordered shutdown; the
	// shell's graceful-stop wait must exceed it.
	ShutdownBudgetSeconds int `json:"shutdown_budget_seconds"`
}

// Values is the embedded contract.
var Values = func() Contract {
	var value Contract
	if err := json.Unmarshal(contractJSON, &value); err != nil {
		panic(err)
	}
	return value
}()
