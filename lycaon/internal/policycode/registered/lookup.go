// Package registered resolves a code read from data against the policy rows of
// a catalog, including installed packs' and projects' rules.
package registered

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
)

// SessionCodes resolves a code identifier against the policy rows of the
// catalog in effect for a session: device, pack and project rows.
type SessionCodes interface {
	PolicyCode(ctx context.Context, sessionID, id string) (policycode.Code, bool)
}

// Lookup returns the code id names in the device catalog: a row of its policy
// registry, or a stock catalog code such as an approval outcome or a retired
// code. A code stored by a session resolves through In with the policy rows
// of that session's catalog.
func Lookup(id string) (policycode.Code, bool) {
	policy, _ := hintregistry.ListEffective()
	return In(policy, id)
}

// In returns the code id names among policy, the rows of the catalog in
// effect, or a stock catalog code such as an approval outcome or a retired
// code.
func In(policy []hintregistry.Entry, id string) (policycode.Code, bool) {
	id = strings.TrimSpace(id)
	for _, entry := range policy {
		if entry.Code == id {
			return Row(entry), true
		}
	}
	return policycode.Resolve(id)
}

// Row returns the code a policy registry row declares, for a consumer that
// compiles the row itself, such as a policy rule.
func Row(entry hintregistry.Entry) policycode.Code {
	return policycode.New(entry.Code, entry.Properties.UIVisibility, codevalue.Key{})
}
